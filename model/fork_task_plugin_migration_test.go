package model

import (
	"encoding/base64"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/plugins"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

func TestForkTaskPluginMigration(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case "sqlite":
				driver = sqlite.Open(":memory:")
			case "mysql":
				dsn := os.Getenv("TEST_MYSQL_DSN")
				if dsn == "" {
					t.Skip("TEST_MYSQL_DSN is not configured")
				}
				driver = mysql.Open(dsn)
			case "postgres":
				dsn := os.Getenv("TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("TEST_POSTGRES_DSN is not configured")
				}
				driver = postgres.Open(dsn)
			}
			db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: fmt.Sprintf("fork_%d_", time.Now().UnixNano())}})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(1)
			t.Cleanup(func() { _ = db.Migrator().DropTable(&Task{}, &Channel{}, &Option{}); require.NoError(t, sqlDB.Close()) })
			require.NoError(t, db.AutoMigrate(&Channel{}, &Task{}, &Option{}))
			legacy := Channel{Type: constant.ChannelTypeTaskPlugin, Name: "MediaKit", Key: "ark|media"}
			other := Channel{Type: constant.ChannelTypeTaskPlugin, Name: "Sora", Setting: common.GetPointer(`{"task_plugin_key":"sora"}`)}
			require.NoError(t, db.Create(&legacy).Error)
			require.NoError(t, db.Create(&other).Error)
			encode := base64.RawURLEncoding.EncodeToString
			tasks := []Task{
				{TaskID: "public-generation", Platform: "61", ChannelId: legacy.Id, Status: TaskStatusInProgress, Quota: 567, PrivateData: TaskPrivateData{UpstreamTaskID: "dmk:v1:g:1080p:" + encode([]byte("ark/one")), BillingContext: &TaskBillingContext{GroupRatio: 1.5}}},
				{TaskID: "public-enhancement", Platform: "61", ChannelId: legacy.Id, Status: TaskStatusInProgress, Quota: 789, PrivateData: TaskPrivateData{UpstreamTaskID: "dmk:v1:m:720p:" + encode([]byte("ark-two")) + ":" + encode([]byte("media-two")), UsageTokens: 1357, UsageDurationSeconds: 5}},
			}
			require.NoError(t, db.Create(&tasks).Error)
			for range 2 {
				require.NoError(t, migrateForkTaskPlugins(db))
			}
			var got Channel
			require.NoError(t, db.First(&got, legacy.Id).Error)
			assert.Equal(t, constant.TaskPluginDoubaoMediaKit, got.GetSetting().TaskPluginKey)
			assert.Equal(t, "ark|media", got.Key)
			require.NoError(t, db.First(&other, other.Id).Error)
			assert.Equal(t, "sora", other.GetSetting().TaskPluginKey)
			for index, original := range tasks {
				var task Task
				require.NoError(t, db.First(&task, original.ID).Error)
				assert.Equal(t, original.TaskID, task.TaskID)
				assert.Equal(t, original.Quota, task.Quota)
				assert.Equal(t, original.PrivateData.BillingContext, task.PrivateData.BillingContext)
				assert.Equal(t, constant.TaskPlatform(constant.TaskPluginDoubaoMediaKit), task.Platform)
				var state map[string]any
				require.NoError(t, common.Unmarshal(task.PrivateData.PluginState, &state))
				if index == 0 {
					assert.Equal(t, "generation", state["phase"])
					assert.Equal(t, "ark/one", task.GetUpstreamTaskID())
				} else {
					assert.Equal(t, "enhancement", state["phase"])
					assert.Equal(t, "media-two", state["mediaTaskId"])
					assert.Equal(t, float64(1357), state["tokens"])
					assert.Equal(t, float64(5), state["duration"])
				}
			}
			// Channels created after migration must never be mistaken for legacy rows.
			newChannel := Channel{Type: constant.ChannelTypeTaskPlugin, Name: "unbound"}
			require.NoError(t, db.Create(&newChannel).Error)
			require.NoError(t, migrateForkTaskPlugins(db))
			require.NoError(t, db.First(&newChannel, newChannel.Id).Error)
			assert.Empty(t, newChannel.GetSetting().TaskPluginKey)
		})
	}
}

func TestSeedancePluginPricingMigration(t *testing.T) {
	registry := jsplugin.NewRegistry()
	for _, key := range []string{constant.TaskPluginDoubao, constant.TaskPluginDoubaoMediaKit} {
		source, err := plugins.Source(key)
		require.NoError(t, err)
		_, err = registry.RegisterFactory(source, jsplugin.Options{Key: key})
		require.NoError(t, err)
	}
	factory := registry.Snapshot().Factory
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case common.DatabaseTypeSQLite:
				driver = sqlite.Open(":memory:")
			case common.DatabaseTypeMySQL:
				dsn := os.Getenv("TEST_MYSQL_DSN")
				if dsn == "" {
					t.Skip("TEST_MYSQL_DSN is not configured")
				}
				driver = mysql.Open(dsn)
			case common.DatabaseTypePostgreSQL:
				dsn := os.Getenv("TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("TEST_POSTGRES_DSN is not configured")
				}
				driver = postgres.Open(dsn)
			}
			previousDialect := common.MainDatabaseType()
			common.SetMainDatabaseType(dialect)
			t.Cleanup(func() { common.SetMainDatabaseType(previousDialect) })
			db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: fmt.Sprintf("seed_%d_", time.Now().UnixNano())}})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(1)
			t.Cleanup(func() {
				require.NoError(t, db.Migrator().DropTable(&Option{}, &Channel{}, &SystemTask{}))
				require.NoError(t, sqlDB.Close())
			})
			require.NoError(t, db.AutoMigrate(&Option{}, &Channel{}, &SystemTask{}))
			if dialect == common.DatabaseTypeSQLite {
				var version string
				require.NoError(t, db.Raw("SELECT sqlite_version()").Scan(&version).Error)
				t.Logf("SQLite %s", version)
			}

			for range 2 {
				require.NoError(t, migrateSeedancePluginPricing(db, factory))
			}
			var count int64
			require.NoError(t, db.Model(&Option{}).Where(&Option{Key: billing_setting.PluginBillingExprOption}).Count(&count).Error)
			assert.Zero(t, count, "a clean install has no legacy prices to copy")
			require.NoError(t, db.Delete(&Option{Key: seedancePluginPricingMigrationKey}).Error)

			const modelName = "doubao-seedance-2-0-260128"
			configured := Channel{Type: constant.ChannelTypeDoubaoVideo, Models: modelName}
			require.NoError(t, db.Create(&configured).Error)
			require.NoError(t, migrateSeedancePluginPricing(db, factory))
			var defaultOption Option
			require.NoError(t, db.Where(&Option{Key: billing_setting.PluginBillingExprOption}).Take(&defaultOption).Error)
			var defaults map[string]string
			require.NoError(t, common.UnmarshalJsonStr(defaultOption.Value, &defaults))
			require.Len(t, defaults, 1)
			assert.NotEmpty(t, defaults["doubao::"+modelName], "existing channels using the legacy defaults get a price")
			require.NoError(t, db.Delete(&defaultOption).Error)
			require.NoError(t, db.Delete(&Option{Key: seedancePluginPricingMigrationKey}).Error)

			const fast = "doubao-seedance-2-0-fast-260128"
			const existing = `tier("manual", u("tokens") * 10 / 1000000)`
			saved := []Option{
				{Key: ratio_setting.SeedancePriceOptionKey, Value: `{
					"` + modelName + `":{"text":{"480p":24,"720p":32,"1080p":40},"video":{"480p":12,"720p":16,"1080p":20}},
					"` + fast + `":{"text":{"720p":32},"video":{"720p":16}},
					"unpriced-reference":{"text":{"480p":8}},
					"legacy-alias":{"text":{"480p":8},"video":{"480p":4}}
				}`},
				{Key: ratio_setting.SeedanceSuperResolutionOptionKey, Value: `{"480_to_720":0.16,"720_to_1080":0.24}`},
				{Key: "USDExchangeRate", Value: "8"},
				{Key: billing_setting.PluginBillingExprOption, Value: `{"doubao::` + fast + `":` + fmt.Sprintf("%q", existing) + `}`},
			}
			require.NoError(t, db.Create(&saved).Error)
			mapping := `{"legacy-alias":"` + modelName + `","unpriced-reference":"` + modelName + `"}`
			require.NoError(t, db.Create(&Channel{Type: constant.ChannelTypeDoubaoVideo, Models: "legacy-alias,unpriced-reference", ModelMapping: &mapping}).Error)

			require.NoError(t, migrateSeedancePluginPricing(db, factory))
			var row Option
			require.NoError(t, db.Where(&Option{Key: billing_setting.PluginBillingExprOption}).Take(&row).Error)
			var expressions map[string]string
			require.NoError(t, common.UnmarshalJsonStr(row.Value, &expressions))
			assert.Equal(t, existing, expressions["doubao::"+fast])
			assert.NotContains(t, expressions, "doubao::unpriced-reference")
			for _, check := range []struct {
				plugin, model, resolution, input string
				want                             float64
			}{
				{"doubao", modelName, "720p", "none", 4},
				{"doubao", modelName, "1080p", "video", 2.5},
				{"doubao", "legacy-alias", "720p", "none", 1},
				{"doubao-mediakit", modelName, "480p", "none", 3.10},
				{"doubao-mediakit", modelName, "720p", "none", 3.15},
				{"doubao-mediakit", modelName, "1080p", "video", 2.15},
			} {
				expr := expressions[billing_setting.PluginBillingExprKey(check.plugin, check.model)]
				require.NotEmpty(t, expr)
				cost, _, err := billingexpr.RunExprWithRequest(expr, billingexpr.TokenParams{}, billingexpr.RequestInput{Usage: map[string]any{
					"tokens": 1000000.0, "seconds": 5.0, "resolution": check.resolution, "video_input": check.input,
				}})
				require.NoError(t, err)
				assert.InDelta(t, check.want, cost, 1e-9, "%s/%s/%s", check.plugin, check.resolution, check.input)
			}
			const edited = `{"doubao::` + modelName + `":"edited after upgrade"}`
			require.NoError(t, db.Model(&row).Update("value", edited).Error)
			require.NoError(t, migrateSeedancePluginPricing(db, factory))
			require.NoError(t, db.Where(&Option{Key: row.Key}).Take(&row).Error)
			assert.Equal(t, edited, row.Value)
			var legacy Option
			require.NoError(t, db.Where(&Option{Key: saved[0].Key}).Take(&legacy).Error)
			assert.Equal(t, saved[0].Value, legacy.Value)
		})
	}
}
