package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/gin-gonic/gin"
	"github.com/golang-migrate/migrate/v4"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// 使用生产迁移器建表，防止 AutoMigrate 自动补列掩盖接入向导的迁移遗漏。
// 不可 t.Parallel：dialecttest.PG 会切换进程工作目录（迁移链按 CWD 解析）。
func TestOnboarding_Commit_MigrationSchema(t *testing.T) {
	projectRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	for _, upgrade := range []bool{false, true} {
		name := "fresh"
		if upgrade {
			name = "upgrade"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			var db *gorm.DB
			var dia dialect.Dialect
			expectedKeys := 1
			if upgrade {
				// 模拟停在 000077 的已部署库（key_source/source_vendor 之前），并保留一条已有密钥。
				pg := dialecttest.PG(t, dialecttest.NoMigrate())
				t.Chdir(projectRoot)
				m, err := migrate.New("file://migrations/postgres", pg.URL())
				require.NoError(t, err)
				require.NoError(t, m.Migrate(77))
				_, _ = m.Close()
				db, dia = pg.DB, pg.Dia
				require.NoError(t, db.Exec("INSERT INTO api_keys (name, key_hash, key_prefix) VALUES ('legacy', 'legacy-hash', 'cl-old')").Error)
				require.NoError(t, dia.RunMigrations(ctx))
				expectedKeys++
			} else {
				pg := dialecttest.PG(t)
				db, dia = pg.DB, pg.Dia
			}

			h := newOnboardingHandlerForTest(db)
			c, w := newTestContext(t, http.MethodPost, "/admin/api/system/onboarding", gin.H{
				"provider": gin.H{"name": "migration-provider", "display_name": "迁移接入测试", "adapter_type": "openai_compatible", "base_url": "https://8.8.8.8/v1", "api_key": "test-only"},
				"models":   []gin.H{{"model_name": "migration-model", "provider_model": "upstream-model"}},
				"currency": "CNY",
				"key":      gin.H{"name": "migration-key"},
			})
			// 不引用不存在的用户；本测试只验证真实迁移后的接入事务。
			setAdminContext(c, 0, 0, "admin")
			h.Commit(c)
			require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
			var response struct {
				Data struct {
					ProviderID int64   `json:"provider_id"`
					ModelIDs   []int64 `json:"model_ids"`
					Key        string  `json:"key"`
				} `json:"data"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			require.Positive(t, response.Data.ProviderID)
			require.Len(t, response.Data.ModelIDs, 1)
			require.True(t, strings.HasPrefix(response.Data.Key, "cl-"))
			var hashes int64
			require.NoError(t, db.Table("api_key_hashes").Count(&hashes).Error)
			require.EqualValues(t, 1, hashes)

			var metadata []struct {
				KeySource       string
				SourceVendor    string
				PriceMultiplier float64
			}
			require.NoError(t, db.Table("api_keys").Select("key_source, source_vendor, price_multiplier").Scan(&metadata).Error)
			require.Len(t, metadata, expectedKeys)
			for _, key := range metadata {
				require.Equal(t, "native", key.KeySource)
				require.Empty(t, key.SourceVendor)
				require.Equal(t, 1.0, key.PriceMultiplier)
			}

			// 重复启动不会重复迁移，也不会丢失旧密钥或新建密钥。
			require.NoError(t, dia.RunMigrations(ctx))
			var keyCount int64
			require.NoError(t, db.Table("api_keys").Count(&keyCount).Error)
			require.EqualValues(t, expectedKeys, keyCount)
		})
	}
}
