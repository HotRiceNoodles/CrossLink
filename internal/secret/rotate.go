package secret

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/redis/go-redis/v9"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// Master-key rotation: moves every stored secret from the active key to a new one.

// storedSecret is a column that holds values encrypted with the master key. A json column holds a
// document whose string values may individually be encrypted.
type storedSecret struct {
	table, column string
	json          bool
}

// The list every rotation and every key check walks. A new home for encrypted values must be added
// here, or a rotation leaves it behind for good.
var storedSecrets = []storedSecret{
	{table: "providers", column: "api_key"},
	{table: "providers", column: "extra_config", json: true},
	{table: "provider_accounts", column: "api_key"}, // the keys of a provider's plan pool
	{table: "review_services", column: "credential"},
	{table: "mcp_servers", column: "auth_config", json: true},
	{table: "sso_providers", column: "client_secret"},
}

// KeySMTPPassword is the system_settings row that holds the mail password, encrypted.
const KeySMTPPassword = "smtp_password"

// redisEncryptedKeyPatterns: the hashes a running gateway keeps for a while with the caller's key
// inside (field api_key_enc), encrypted. They are rewritten in place, so their TTL is untouched.
var redisEncryptedKeyPatterns = []string{"cl:video:task:*", "batchbilling:*", "batchowner:*"}

// UndecryptableError names a stored value the active key cannot open. Nothing is written when one
// turns up: rotating past it would leave it unreadable for good.
type UndecryptableError struct {
	Where string // table:id.column
	Err   error
}

func (e *UndecryptableError) Error() string {
	return fmt.Sprintf("%s cannot be decrypted with the active key (%v): nothing was changed", e.Where, e.Err)
}

func (e *UndecryptableError) Unwrap() error { return e.Err }

// RotateReport counts what a rotation touched.
type RotateReport struct {
	Providers        int      `json:"providers"`         // rows whose api_key or extra_config changed
	ProviderFields   int      `json:"provider_fields"`   // values inside those rows
	ProviderAccounts int      `json:"provider_accounts"` // plan-pool account rows whose api_key changed
	ReviewServices   int      `json:"review_services"`
	MCPServers       int      `json:"mcp_servers"`
	SSOProviders     int      `json:"sso_providers"`
	SMTPPassword     bool     `json:"smtp_password"`
	RedisKeys        int      `json:"redis_keys"`              // hashes rewritten after the commit
	RedisSkipped     []string `json:"redis_skipped,omitempty"` // left as they were: readable through the previous key until they expire
	// KeyRecordedInDB: system_settings held the key before the rotation and still does — a
	// deployment that keeps its key in the database rather than in its configuration.
	KeyRecordedInDB bool `json:"key_recorded_in_db"`
}

// Rotate moves every stored secret from old's key to next's:
//
//   - the database, in one transaction; nothing changes when a value cannot be decrypted;
//   - then the Redis hashes a running gateway keeps, hash by hash. One that cannot be read is left
//     alone and reported: it stays readable through the previous key until it expires.
//
// The key itself is not written anywhere new. A system_settings row that already holds it — a
// deployment that keeps its key in the database — is refreshed, together with the row of the key
// retired, so the next process started still finds it. Where the key lives in the configuration
// the database stays free of it: the operator sets CL_ENCRYPTION_KEY (and, for what the retired
// key still opens, CL_PREVIOUS_ENCRYPTION_KEY) before starting the instances again.
//
// A request the running service writes while the transaction is open is still encrypted with the
// previous key. The fallback covers it; stopping the service for the rotation avoids it.
func Rotate(ctx context.Context, db *gorm.DB, rdb redis.UniversalClient, old, next *EncryptedDBStore, nextKey string) (*RotateReport, error) {
	tx := db.WithContext(ctx).Begin()
	if tx.Error != nil {
		return nil, fmt.Errorf("begin transaction: %w", tx.Error)
	}
	report, err := ReencryptDB(tx, old, next)
	if err != nil {
		tx.Rollback()
		return nil, err
	}
	var recorded model.SystemSetting
	report.KeyRecordedInDB = tx.Where("system_settings.key = ?", KeyEncryption).First(&recorded).Error == nil && recorded.Value != ""
	rows := []model.SystemSetting{{Key: KeyEncryptionRotatedAt, Value: time.Now().UTC().Format(time.RFC3339)}}
	if report.KeyRecordedInDB {
		rows = append(rows, model.SystemSetting{Key: KeyEncryption, Value: nextKey})
		if previous := old.Key(); previous != nextKey {
			rows = append(rows, model.SystemSetting{Key: KeyEncryptionPrevious, Value: previous})
		}
	}
	for _, row := range rows {
		if err := tx.Save(&row).Error; err != nil {
			tx.Rollback()
			return nil, fmt.Errorf("persist %s: %w", row.Key, err)
		}
	}
	if err := tx.Commit().Error; err != nil {
		return nil, fmt.Errorf("commit rotation: %w", err)
	}
	if rdb != nil {
		report.RedisKeys, report.RedisSkipped, err = ReencryptRedis(ctx, rdb, old, next)
	}
	return report, err
}

// ReencryptDB re-encrypts, inside tx, every stored value that is encrypted with old's key under
// next's. Plaintext values and secret references are left alone.
func ReencryptDB(tx *gorm.DB, old, next *EncryptedDBStore) (*RotateReport, error) {
	report := &RotateReport{}
	touched := map[int64]bool{} // provider rows: a row can be visited once per column
	r := reencryptor{old: old, next: next}
	err := forEachStored(tx, func(s storedSecret, id int64, value []byte) error {
		var (
			out   any
			count int
			err   error
		)
		if s.json {
			var doc []byte
			doc, count, err = r.json(value)
			out = datatypes.JSON(doc)
		} else {
			var str string
			str, count, err = r.string(value)
			out = str
		}
		if err != nil {
			return &UndecryptableError{Where: fmt.Sprintf("%s:%d.%s", s.table, id, s.column), Err: err}
		}
		if count == 0 {
			return nil
		}
		if err := tx.Table(s.table).Where("id = ?", id).Update(s.column, out).Error; err != nil {
			return fmt.Errorf("update %s %d: %w", s.table, id, err)
		}
		switch s.table {
		case "providers":
			touched[id] = true
			if s.json {
				report.ProviderFields += count
			} else {
				report.ProviderFields++
			}
		case "provider_accounts":
			report.ProviderAccounts++
		case "review_services":
			report.ReviewServices++
		case "mcp_servers":
			report.MCPServers++
		case "sso_providers":
			report.SSOProviders++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	report.Providers = len(touched)

	var smtp model.SystemSetting
	err = tx.Where("system_settings.key = ?", KeySMTPPassword).First(&smtp).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
	case err != nil:
		return nil, fmt.Errorf("read %s: %w", KeySMTPPassword, err)
	case IsEncryptedRef(smtp.Value):
		value, count, err := r.string([]byte(smtp.Value))
		if err != nil {
			return nil, &UndecryptableError{Where: "system_settings:" + KeySMTPPassword, Err: err}
		}
		if count > 0 {
			if err := tx.Model(&model.SystemSetting{}).Where("system_settings.key = ?", KeySMTPPassword).Update("value", value).Error; err != nil {
				return nil, fmt.Errorf("update %s: %w", KeySMTPPassword, err)
			}
			report.SMTPPassword = true
		}
	}
	return report, nil
}

// CountUndecryptable reports, by table and column, how many stored values the store cannot open —
// the active key does not match the data. The rotation command shows it for a dry run and the
// server logs it at boot. UndecryptableRows names the rows.
func CountUndecryptable(db *gorm.DB, store *EncryptedDBStore) (map[string]int, error) {
	rows, err := UndecryptableRows(db, store)
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int, len(rows))
	for where, ids := range rows {
		counts[where] = len(ids)
	}
	return counts, nil
}

// UndecryptableRows is CountUndecryptable with the rows: by table and column, the ids of the rows
// whose secret has to be entered again (or the setting's key, for the mail password).
func UndecryptableRows(db *gorm.DB, store *EncryptedDBStore) (map[string][]string, error) {
	bad := map[string][]string{}
	r := reencryptor{old: store, next: store}
	err := forEachStored(db, func(s storedSecret, id int64, value []byte) error {
		var err error
		if s.json {
			_, _, err = r.json(value)
		} else {
			_, _, err = r.string(value)
		}
		if err != nil {
			where := s.table + "." + s.column
			bad[where] = append(bad[where], strconv.FormatInt(id, 10))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var smtp model.SystemSetting
	err = db.Where("system_settings.key = ?", KeySMTPPassword).First(&smtp).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
	case err != nil:
		return nil, fmt.Errorf("read %s: %w", KeySMTPPassword, err)
	case IsEncryptedRef(smtp.Value):
		if _, _, err := r.string([]byte(smtp.Value)); err != nil {
			bad["system_settings."+KeySMTPPassword] = []string{KeySMTPPassword}
		}
	}
	return bad, nil
}

// forEachStored hands fn every stored value that looks encrypted. fn's error stops the walk.
func forEachStored(db *gorm.DB, fn func(s storedSecret, id int64, value []byte) error) error {
	for _, s := range storedSecrets {
		if !db.Migrator().HasTable(s.table) {
			continue
		}
		// A column is read whole before any row is touched: the walk updates rows inside the same
		// transaction, and a cursor left open keeps its connection busy (PostgreSQL: "conn busy").
		var values []struct {
			ID    int64
			Value []byte `gorm:"column:value"`
		}
		if err := db.Table(s.table).Select("id, " + s.column + " AS value").Find(&values).Error; err != nil {
			return fmt.Errorf("scan %s: %w", s.table, err)
		}
		for _, v := range values {
			if !looksEncrypted(v.Value) {
				continue
			}
			if err := fn(s, v.ID, v.Value); err != nil {
				return err
			}
		}
	}
	return nil
}

func looksEncrypted(value []byte) bool {
	return bytes.Contains(value, []byte("enc://")) || bytes.Contains(value, []byte("enc2://"))
}

type reencryptor struct {
	old, next *EncryptedDBStore
}

// string re-encrypts a whole value. count is 0 for anything that is not an encrypted value.
func (r reencryptor) string(value []byte) (string, int, error) {
	v := string(value)
	if !IsEncryptedRef(v) {
		return v, 0, nil
	}
	plain, err := r.old.Decrypt(v)
	if err != nil {
		return "", 0, err
	}
	enc, err := r.next.Encrypt(plain)
	if err != nil {
		return "", 0, err
	}
	return enc, 1, nil
}

// json re-encrypts every encrypted string anywhere in a JSON document and returns the document
// rewritten, and how many values changed. A document that is not JSON is reported as unchanged.
func (r reencryptor) json(raw []byte) ([]byte, int, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, 0, nil
	}
	doc, count, err := r.walk(doc)
	if err != nil || count == 0 {
		return nil, count, err
	}
	out, err := json.Marshal(doc)
	return out, count, err
}

// walk returns v with every encrypted string in it re-encrypted, and how many changed.
func (r reencryptor) walk(v any) (any, int, error) {
	switch x := v.(type) {
	case string:
		if !IsEncryptedRef(x) {
			return x, 0, nil
		}
		plain, err := r.old.Decrypt(x)
		if err != nil {
			return x, 0, err
		}
		enc, err := r.next.Encrypt(plain)
		if err != nil {
			return x, 0, err
		}
		return enc, 1, nil
	case map[string]any:
		count := 0
		for k, item := range x {
			next, c, err := r.walk(item)
			if err != nil {
				return x, count, err
			}
			x[k] = next
			count += c
		}
		return x, count, nil
	case []any:
		count := 0
		for i, item := range x {
			next, c, err := r.walk(item)
			if err != nil {
				return x, count, err
			}
			x[i] = next
			count += c
		}
		return x, count, nil
	}
	return v, 0, nil
}

// ReencryptRedis re-encrypts the encrypted fields of the hashes named by redisEncryptedKeyPatterns.
// A hash with a field the active key cannot open is not touched and is returned in skipped.
func ReencryptRedis(ctx context.Context, rdb redis.UniversalClient, old, next *EncryptedDBStore) (rewritten int, skipped []string, err error) {
	for _, pattern := range redisEncryptedKeyPatterns {
		iter := rdb.Scan(ctx, 0, pattern, 200).Iterator()
		for iter.Next(ctx) {
			key := iter.Val()
			fields, err := rdb.HGetAll(ctx, key).Result()
			if err != nil {
				// not a hash, or gone already: none of ours
				continue
			}
			updates := map[string]interface{}{}
			readable := true
			for name, value := range fields {
				if !IsEncryptedRef(value) {
					continue
				}
				plain, err := old.Decrypt(value)
				if err != nil {
					readable = false
					break
				}
				updates[name], err = next.Encrypt(plain)
				if err != nil {
					return rewritten, skipped, err
				}
			}
			switch {
			case !readable:
				skipped = append(skipped, key)
			case len(updates) > 0:
				if err := rdb.HSet(ctx, key, updates).Err(); err != nil {
					return rewritten, skipped, fmt.Errorf("rewrite %s: %w", key, err)
				}
				rewritten++
			}
		}
		if err := iter.Err(); err != nil {
			return rewritten, skipped, err
		}
	}
	return rewritten, skipped, nil
}
