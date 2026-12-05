package main

// `crosslink -rotate-encryption-key` moves every stored secret to a new master key.
//
// The key in CL_ENCRYPTION_KEY / secret_manager.encryption_key (or the system_settings row an
// earlier rotation or setup wizard left) encrypts provider credentials, the keys of a provider's
// plan pool, the mail password, MCP server credentials, review service credentials and SSO client
// secrets. When a key has been
// exposed — committed, printed, baked into an image — changing the configuration alone is not
// enough: the data is still under the old key. This command re-encrypts all of it.
//
//	crosslink -rotate-encryption-key -dry-run                   # check only: can the active key open everything, what would move
//	crosslink -rotate-encryption-key -yes -new-key-file <file>  # re-encrypt under the key the file holds
//	crosslink -rotate-encryption-key -yes -new-key-out <file>   # generate a key into the file, re-encrypt under it
//
// The new key always ends up in a file, never only on this terminal: after the rotation it is the
// only thing that opens the stored secrets. The key it retires is written next to it, as
// <file>.previous, for CL_PREVIOUS_ENCRYPTION_KEY.
//
// It reads the same configuration as the server and never starts one. Stop the server first when
// you can: a value written while the rotation runs is still under the previous key (which serves
// as a fallback, so nothing breaks either way). The database is not given a copy of the key
// unless it held one already. Afterwards set CL_ENCRYPTION_KEY to the new key and restart every
// gateway and guard instance.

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
	keyFile := flags.String("new-key-file", "", "file holding the new key, base64")
	keyOut := flags.String("new-key-out", "", "generate the new key and write it to this file")
	skipRedis := flags.Bool("skip-redis", false, "leave the hashes a running gateway keeps in Redis under the previous key (they stay readable until they expire)")
	if err := flags.Parse(args[1:]); err != nil {
		return true, 2
	}
	err := runRotateKey(*dryRun || !*yes, *keyFile, *keyOut, *skipRedis, os.Stdout)
	var left *redisLeftBehind
	switch {
	case errors.As(err, &left):
		// Everything the database holds is under the new key; only the hashes in Redis that
		// could not be rewritten wait for the key retired to let them expire.
		slog.Warn("stored secrets were rotated; some redis hashes stay under the key retired until they expire", "error", left.err)
		return true, 1
	case err != nil:
		slog.Error("key rotation failed", "error", err)
		return true, 1
	}
	return true, 0
}

func runRotateKey(dryRun bool, keyFile, keyOut string, skipRedis bool, out io.Writer) error {
	cfg, err := config.Load("")
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	return rotate(cfg, rotateOptions{dryRun: dryRun, keyFile: keyFile, keyOut: keyOut, skipRedis: skipRedis}, out)
}

// rotateOptions is what rotate needs besides the configuration.
type rotateOptions struct {
	dryRun    bool
	keyFile   string // read the new key from here
	keyOut    string // generate the new key and write it here
	skipRedis bool
}

func rotate(cfg *config.Config, opt rotateOptions, out io.Writer) error {
	if opt.keyFile != "" && opt.keyOut != "" {
		return errors.New("-new-key-file and -new-key-out are alternatives: one names where the new key comes from, the other where it is written")
	}
	if !opt.dryRun && opt.keyFile == "" && opt.keyOut == "" {
		return errors.New("the new key needs a file: after the rotation it is the only thing that opens the stored secrets. Pass -new-key-file <file> holding a key you generated (openssl rand -base64 32; 16 in GM mode), or -new-key-out <file> to have one written there")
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
		return errors.New("no encryption key is configured (CL_ENCRYPTION_KEY or system_settings.encryption_key): there is nothing to rotate; set CL_ENCRYPTION_KEY and start the server once to encrypt stored secrets")
	}
	undecryptable, err := secret.UndecryptableRows(db, store)
	if err != nil {
		return err
	}
	if len(undecryptable) > 0 {
		return fmt.Errorf("the active key cannot open %s; restore the key the data was written with (or name it in CL_PREVIOUS_ENCRYPTION_KEY), or enter the secret again on those rows, before rotating", describeRows(undecryptable))
	}

	var newKey string
	keyPath := opt.keyFile
	switch {
	case opt.keyFile != "":
		raw, err := os.ReadFile(opt.keyFile)
		if err != nil {
			return fmt.Errorf("read new key: %w", err)
		}
		newKey = strings.TrimSpace(string(raw))
	default:
		if newKey, err = secret.GenerateKey(cp); err != nil {
			return err
		}
		keyPath = opt.keyOut
	}
	next, err := secret.NewEncryptedDBStore(newKey, cp)
	if err != nil {
		return fmt.Errorf("invalid new key: %w", err)
	}
	if newKey == active {
		_, err = fmt.Fprintln(out, "the new key is already the active key: nothing to do")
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
	if !opt.skipRedis && cfg.Redis.Addr() != "" {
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
	if opt.dryRun {
		fmt.Fprintln(out, "nothing was written. Run again with -yes to rotate.")
		return nil
	}

	// The key is put in its file before anything is re-encrypted under it.
	generated := opt.keyOut != ""
	if generated {
		if err := writeKeyFile(opt.keyOut, newKey); err != nil {
			return fmt.Errorf("write the new key: %w", err)
		}
		fmt.Fprintf(out, "\nnew master key written to %s\n", opt.keyOut)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	report, err := secret.Rotate(ctx, db, rdb, store, next, newKey)
	if report == nil {
		// Nothing changed: a key generated for this attempt opens nothing and is not kept.
		if generated {
			os.Remove(opt.keyOut)
		}
		return err
	}
	fmt.Fprintln(out, "rotation complete:")
	writePreview(out, report)
	fmt.Fprintf(out, "  redis hashes rewritten: %d\n", report.RedisKeys)
	for _, key := range report.RedisSkipped {
		fmt.Fprintf(out, "  redis hash %s was left as it was (readable through the previous key until it expires)\n", key)
	}

	previousPath := keyPath + ".previous"
	if err := writeKeyFile(previousPath, active); err != nil {
		fmt.Fprintf(out, "\nthe key retired could not be written to %s: %v\n", previousPath, err)
	} else {
		fmt.Fprintf(out, "\nthe key retired is in %s\n", previousPath)
	}

	fmt.Fprintln(out)
	if report.KeyRecordedInDB {
		fmt.Fprintln(out, "the database still records the key, as it did before. Set CL_ENCRYPTION_KEY to the new key and CL_PREVIOUS_ENCRYPTION_KEY to the retired one, then restart: at startup the instance removes its database copies by itself.")
	} else {
		fmt.Fprintln(out, "the database holds no key. Set CL_ENCRYPTION_KEY to the new key before starting the instances: with the old one still configured, none of the stored secrets can be read.")
	}
	if rdb == nil || len(report.RedisSkipped) > 0 {
		fmt.Fprintln(out, "data in redis may still be under the key retired: also set CL_PREVIOUS_ENCRYPTION_KEY to it until that data has expired, then remove the variable.")
	}
	fmt.Fprintln(out, "next: restart every gateway and guard instance.")
	if err != nil {
		return &redisLeftBehind{err}
	}
	return nil
}

// redisLeftBehind is the error of a rotation whose database part committed but whose Redis hashes
// were not all rewritten.
type redisLeftBehind struct{ err error }

func (e *redisLeftBehind) Error() string { return e.err.Error() }
func (e *redisLeftBehind) Unwrap() error { return e.err }

// writeKeyFile writes a key to a file only its owner may read. It never replaces a file holding
// another key: a key file is not something to overwrite by accident. A file that already holds
// this key is left as it is.
func writeKeyFile(path, key string) error {
	if existing, err := os.ReadFile(path); err == nil {
		if strings.TrimSpace(string(existing)) == key {
			return nil
		}
		return fmt.Errorf("%s already holds another key", path)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(f, key); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	return f.Close()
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
	fmt.Fprintf(out, "  plan pool account keys: %d\n", r.ProviderAccounts)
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
