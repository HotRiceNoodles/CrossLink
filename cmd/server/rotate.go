package main

// `crosslink -rotate-encryption-key` moves every stored secret to a new master key.
//
// The key in CL_ENCRYPTION_KEY / secret_manager.encryption_key (or the system_settings row a
// setup wizard or an earlier rotation left) encrypts provider credentials, the mail password, MCP
// server credentials, review service credentials and SSO client secrets. When a key has been
// exposed — committed, printed, baked into an image — changing the configuration alone is not
// enough: the data is still under the old key. This command re-encrypts all of it.
//
//	crosslink -rotate-encryption-key                 # check only: can the active key open everything, what would move
//	crosslink -rotate-encryption-key -yes            # do it, with a generated key
//	crosslink -rotate-encryption-key -yes -new-key-file <file>
//
// It reads the same configuration as the server and never starts one. Stop the server first when
// you can: a value written while the rotation runs is still under the previous key (which is kept
// as a fallback, so nothing breaks either way). Afterwards every gateway and guard instance must
// be restarted to pick up the new key.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/crosslink/internal/app"
	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/secret"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const rotateFlag = "-rotate-encryption-key"

// rotateKeyCommand runs when argv starts with the rotation flag. It returns whether it did, and
// the exit code: 0 done, 1 failed, 2 wrong usage.
func rotateKeyCommand(args []string) (bool, int) {
	if len(args) == 0 || (args[0] != rotateFlag && args[0] != "--"+strings.TrimPrefix(rotateFlag, "-")) {
		return false, 0
	}
	flags := flag.NewFlagSet(rotateFlag, flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	dryRun := flags.Bool("dry-run", false, "check that the active key opens every stored value and list what would move; write nothing")
	yes := flags.Bool("yes", false, "write. Without it the command only checks, like -dry-run")
	keyFile := flags.String("new-key-file", "", "file holding the new key, base64. A key is generated when omitted")
	skipRedis := flags.Bool("skip-redis", false, "leave the hashes a running gateway keeps in Redis under the previous key (they stay readable until they expire)")
	if err := flags.Parse(args[1:]); err != nil {
		return true, 2
	}
	if err := runRotateKey(*dryRun || !*yes, *keyFile, *skipRedis, os.Stdout); err != nil {
		slog.Error("key rotation failed", "error", err)
		return true, 1
	}
	return true, 0
}

func runRotateKey(dryRun bool, keyFile string, skipRedis bool, out io.Writer) error {
	cfg, err := config.Load("")
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	cp, err := crypto.NewProvider(cfg.Crypto.Mode)
	if err != nil {
		return fmt.Errorf("crypto provider: %w", err)
	}
	db, err := openRotateDB(cfg)
	if err != nil {
		return err
	}
	defer func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	}()
	// The command reports what matters itself; GORM's SQL tracing would put ciphertexts on stderr.
	db = db.Session(&gorm.Session{Logger: logger.Discard})

	store, active, err := secret.InitActiveEncryptionWithPrevious(db, cfg.SecretManager.EncryptionKey, cfg.SecretManager.PreviousEncryptionKey, cp)
	if err != nil {
		return fmt.Errorf("encryption key: %w", err)
	}
	if store == nil {
		return errors.New("no encryption key is configured (CL_ENCRYPTION_KEY or system_settings.encryption_key): there is nothing to rotate; set a key and start the server once to encrypt stored secrets")
	}
	undecryptable, err := secret.UndecryptableRows(db, store)
	if err != nil {
		return err
	}
	if len(undecryptable) > 0 {
		return fmt.Errorf("the active key cannot open %s; restore the key the data was written with (or name it in CL_PREVIOUS_ENCRYPTION_KEY), or enter the secret again on those rows, before rotating", describeRows(undecryptable))
	}

	var newKey string
	switch {
	case keyFile != "":
		raw, err := os.ReadFile(keyFile)
		if err != nil {
			return fmt.Errorf("read new key: %w", err)
		}
		newKey = strings.TrimSpace(string(raw))
	default:
		if newKey, err = secret.GenerateKey(cp); err != nil {
			return err
		}
	}
	next, err := secret.NewEncryptedDBStore(newKey, cp)
	if err != nil {
		return fmt.Errorf("invalid new key: %w", err)
	}
	if newKey == active {
		_, err := fmt.Fprintln(out, "the new key is already the active key: nothing to do")
		return err
	}

	// What a rotation would touch, found by running it on a transaction that is rolled back.
	tx := db.Begin()
	if tx.Error != nil {
		return fmt.Errorf("begin transaction: %w", tx.Error)
	}
	preview, err := secret.ReencryptDB(tx, store, next)
	tx.Rollback()
	if err != nil {
		return err
	}

	// nil unless Redis is configured and answers: an interface holding a nil pointer is not nil.
	var rdb redis.UniversalClient
	if !skipRedis && cfg.Redis.Addr() != "" {
		client := app.InitRedis(&cfg.Redis)
		if err := client.Ping(context.Background()).Err(); err != nil {
			fmt.Fprintf(out, "redis at %s does not answer: the hashes a running gateway keeps are left under the previous key (%v)\n", cfg.Redis.Addr(), err)
			client.Close()
		} else {
			rdb = client
			defer client.Close()
		}
	}

	fmt.Fprintf(out, "the active key opens every stored value. Under the new key would move:\n")
	writePreview(out, preview)
	if rdb == nil {
		fmt.Fprintln(out, "  redis hashes: not touched")
	}
	if dryRun {
		fmt.Fprintln(out, "nothing was written. Run again with -yes to rotate.")
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	report, err := secret.Rotate(ctx, db, rdb, store, next, newKey)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "rotation complete:")
	writePreview(out, report)
	fmt.Fprintf(out, "  redis hashes rewritten: %d\n", report.RedisKeys)
	for _, key := range report.RedisSkipped {
		fmt.Fprintf(out, "  redis hash %s was left as it was (readable through the previous key until it expires)\n", key)
	}
	if keyFile == "" {
		// Printed exactly once: the operator needs it for the deployment's configuration.
		fmt.Fprintf(out, "\nnew master key (base64): %s\n", newKey)
		fmt.Fprintln(out, "Keep it in your secret store. It is also recorded in system_settings.encryption_key, but a database dump must not be the only copy.")
	}
	if cfg.SecretManager.EncryptionKey != "" && cfg.SecretManager.EncryptionKey != newKey {
		fmt.Fprintln(out, "\nthe configuration still names the previous key: set CL_ENCRYPTION_KEY (or secret_manager.encryption_key) to the new key. Until then a deleted system_settings row would put the instance back on the old key")
	}
	fmt.Fprintln(out, "\nnext: restart every gateway and guard instance. The previous key is kept as a fallback, so instances still running on it keep working until they do")
	return nil
}

func openRotateDB(cfg *config.Config) (*gorm.DB, error) {
	dia, err := dialect.New(dialect.DBConfig{
		Driver:          cfg.Database.Driver,
		Host:            cfg.Database.Host,
		Port:            cfg.Database.Port,
		User:            cfg.Database.User,
		Password:        cfg.Database.Password,
		DBName:          cfg.Database.DBName,
		SSLMode:         cfg.Database.SSLMode,
		SQLitePath:      cfg.Database.SQLitePath,
		MaxOpenConns:    1,
		MaxIdleConns:    1,
		ConnMaxLifetime: cfg.Database.ConnMaxLifetime,
		ConnMaxIdleTime: cfg.Database.ConnMaxIdleTime,
	})
	if err != nil {
		return nil, fmt.Errorf("create dialect: %w", err)
	}
	db, err := dia.InitDB()
	if err != nil {
		return nil, fmt.Errorf("init database: %w", err)
	}
	return db, nil
}

func writePreview(out io.Writer, r *secret.RotateReport) {
	fmt.Fprintf(out, "  providers: %d row(s), %d value(s)\n", r.Providers, r.ProviderFields)
	fmt.Fprintf(out, "  review service credentials: %d\n", r.ReviewServices)
	fmt.Fprintf(out, "  mcp server credentials: %d\n", r.MCPServers)
	fmt.Fprintf(out, "  sso client secrets: %d\n", r.SSOProviders)
	fmt.Fprintf(out, "  mail password: %s\n", yesNo(r.SMTPPassword))
}

// describeRows names each column with how many values cannot be opened and on which rows.
func describeRows(rows map[string][]string) string {
	parts := make([]string, 0, len(rows))
	for what, ids := range rows {
		parts = append(parts, fmt.Sprintf("%d value(s) in %s (row %s)", len(ids), what, strings.Join(ids, ", ")))
	}
	return strings.Join(parts, ", ")
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
