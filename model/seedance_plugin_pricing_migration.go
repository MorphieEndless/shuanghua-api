package model

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const seedancePluginPricingMigrationKey = "ForkSeedancePluginPricingV1"

func MigrateSeedancePluginPricing() error {
	return migrateSeedancePluginPricing(DB, jsplugin.DefaultRegistry.Snapshot().Factory)
}

// migrateSeedancePluginPricing copies saved legacy prices so non-plugin
// channels and older MediaKit plugin versions can still use their fallback.
func migrateSeedancePluginPricing(db *gorm.DB, factory []jsplugin.Meta) error {
	return db.Transaction(func(tx *gorm.DB) error {
		marker := Option{Key: seedancePluginPricingMigrationKey, Value: "0"}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&marker).Error; err != nil {
			return err
		}
		if err := lockForUpdate(tx).Where(&Option{Key: marker.Key}).Take(&marker).Error; err != nil {
			return err
		}
		if marker.Value == "1" {
			return nil
		}

		changed, err := copySeedancePluginPrices(tx, factory)
		if err != nil {
			return err
		}
		if changed {
			if err := bumpSyncTopic(tx, SyncTopicOptions); err != nil {
				return err
			}
		}
		return tx.Model(&Option{}).Where(&Option{Key: marker.Key}).Update("value", "1").Error
	})
}

func copySeedancePluginPrices(tx *gorm.DB, factory []jsplugin.Meta) (bool, error) {
	var rows []Option
	if err := tx.Where(clause.IN{Column: clause.Column{Name: "key"}, Values: []any{
		ratio_setting.SeedancePriceOptionKey, ratio_setting.SeedanceSuperResolutionOptionKey, "USDExchangeRate",
	}}).Find(&rows).Error; err != nil {
		return false, err
	}
	options := make(map[string]string, len(rows))
	for _, row := range rows {
		options[row.Key] = row.Value
	}
	priceJSON, hasPrices := options[ratio_setting.SeedancePriceOptionKey]
	superResolutionJSON, hasSuperResolution := options[ratio_setting.SeedanceSuperResolutionOptionKey]
	prices, err := ratio_setting.DecodeSeedancePricesJSON(priceJSON)
	if err != nil {
		return false, err
	}
	if len(prices) == 0 {
		prices = ratio_setting.DefaultSeedancePrices()
	}
	superResolution, err := ratio_setting.DecodeSeedanceSuperResolutionJSON(superResolutionJSON)
	if err != nil {
		return false, err
	}
	rate, _ := strconv.ParseFloat(options["USDExchangeRate"], 64)
	if rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
		rate = ratio_setting.USD2RMB
	}

	var channels []Channel
	if err := tx.Select("type", "models", "model_mapping", "setting").Where("type IN ?", []int{
		constant.ChannelTypeDoubaoVideo, constant.ChannelTypeVolcEngine, constant.ChannelTypeNewAPI, constant.ChannelTypeTaskPlugin,
	}).Find(&channels).Error; err != nil {
		return false, err
	}
	targetModels := make(map[string]map[string]string)
	for _, plugin := range factory {
		if plugin.Key != constant.TaskPluginDoubao && plugin.Key != constant.TaskPluginDoubaoMediaKit {
			continue
		}
		models := seedancePricingModels(plugin, channels, prices, hasPrices || hasSuperResolution)
		if len(models) > 0 {
			targetModels[plugin.Key] = models
		}
	}
	if len(targetModels) == 0 {
		return false, nil
	}
	destination := Option{Key: billing_setting.PluginBillingExprOption, Value: "{}"}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&destination).Error; err != nil {
		return false, err
	}
	if err := lockForUpdate(tx).Where(&Option{Key: destination.Key}).Take(&destination).Error; err != nil {
		return false, err
	}
	var overrides map[string]string
	if err := common.UnmarshalJsonStr(destination.Value, &overrides); err != nil {
		return false, fmt.Errorf("read existing plugin pricing: %w", err)
	}
	if overrides == nil {
		overrides = make(map[string]string)
	}
	savedOverrides := maps.Clone(overrides)
	for _, plugin := range factory {
		isMediaKit := plugin.Key == constant.TaskPluginDoubaoMediaKit
		for model, declared := range targetModels[plugin.Key] {
			key := billing_setting.PluginBillingExprKey(plugin.Key, model)
			declaredKey := billing_setting.PluginBillingExprKey(plugin.Key, declared)
			if _, exists := savedOverrides[key]; exists {
				continue
			}
			if _, exists := savedOverrides[declaredKey]; exists {
				continue
			}
			price, _, ok := ratio_setting.ResolveSeedanceModelPrice(prices, model)
			if !ok {
				continue
			}
			schema, _ := plugin.UsageForModel(declared)
			expression := seedancePluginPriceExpression(price, superResolution, schema, rate, isMediaKit)
			if expression == "" {
				continue
			}
			if err := billing_setting.SmokeTestTaskExpr(expression, schema); err != nil {
				return false, fmt.Errorf("validate migrated pricing for %s: %w", key, err)
			}
			overrides[key] = expression
		}
	}
	if len(savedOverrides) == len(overrides) {
		return false, nil
	}
	encoded, err := common.Marshal(overrides)
	if err != nil {
		return false, err
	}
	return true, tx.Model(&Option{}).Where(&Option{Key: destination.Key}).Update("value", string(encoded)).Error
}

// seedancePricingModels migrates built-in defaults only for configured
// channels. Saved prices also cover models not yet attached to channels.
func seedancePricingModels(plugin jsplugin.Meta, channels []Channel, prices map[string]ratio_setting.SeedanceModelPrice, hasSavedPrices bool) map[string]string {
	models := make(map[string]string, len(plugin.Models))
	if hasSavedPrices {
		for _, model := range plugin.Models {
			models[model] = model
		}
	}
	for i := range channels {
		channel := &channels[i]
		if !slices.Contains(plugin.ChannelTypes, channel.Type) && !channel.GetSetting().BindsTaskPlugin(plugin.Key) {
			continue
		}
		var mapping map[string]string
		if mappingJSON := channel.GetModelMapping(); mappingJSON != "" {
			if err := common.UnmarshalJsonStr(mappingJSON, &mapping); err != nil {
				mapping = nil
			}
		}
		for _, model := range channel.GetModels() {
			if slices.Contains(plugin.Models, model) {
				if _, _, priced := ratio_setting.ResolveSeedanceModelPrice(prices, model); priced {
					models[model] = model
				}
				continue
			}
			declared, cyclic := followChannelModelMapping(mapping, model)
			if cyclic || !slices.Contains(plugin.Models, declared) {
				continue
			}
			_, mappedLegacyModel, mappedPriced := ratio_setting.ResolveSeedanceModelPrice(prices, declared)
			if mappedPriced {
				models[declared] = declared
			}
			// Aliases with their own price need their own provider override.
			_, legacyModel, priced := ratio_setting.ResolveSeedanceModelPrice(prices, model)
			if !priced || legacyModel == mappedLegacyModel {
				continue
			}
			if previous, exists := models[model]; exists && previous != declared {
				models[model] = ""
				continue
			}
			models[model] = declared
		}
	}
	for name, declared := range models {
		if declared == "" {
			delete(models, name)
		}
	}
	return models
}

// seedancePluginPriceExpression emits the plugin pricing editor's canonical
// tiers. An entire missing legacy input tier cannot be represented by a price.
func seedancePluginPriceExpression(price ratio_setting.SeedanceModelPrice, superResolution ratio_setting.SeedanceSuperResolutionPrice, schema map[string]jsplugin.UsageFieldSchema, rate float64, isMediaKit bool) string {
	if schema["tokens"].Unit != "token" || isMediaKit && schema["seconds"].Unit != "second" {
		return ""
	}
	resolutions := schema["resolution"].Enum
	inputs := schema["video_input"].Enum
	if len(inputs) == 0 {
		inputs = []string{"none"}
	}
	var expression strings.Builder
	for i, resolution := range resolutions {
		billingResolution := resolution
		enhancement := 0.0
		if isMediaKit {
			source, target, ok := ratio_setting.SeedanceMediaKitPolicy(resolution)
			if !ok {
				return ""
			}
			billingResolution = source
			enhancement = superResolution.From720To1080
			if target == "720p" {
				enhancement = superResolution.From480To720
			}
		}
		for j, input := range inputs {
			unit, ok := price.UnitPriceRMB(billingResolution, input == "video")
			if !ok {
				return ""
			}
			last := i == len(resolutions)-1 && j == len(inputs)-1
			if !last {
				fmt.Fprintf(&expression, `u("resolution") == %q`, resolution)
				if len(inputs) > 1 {
					fmt.Fprintf(&expression, ` && u("video_input") == %q`, input)
				}
				expression.WriteString(" ? ")
			}
			fmt.Fprintf(&expression, `tier(%q, u("tokens") * %s / 1000000`, resolution+"-"+input, strconv.FormatFloat(unit/rate, 'f', -1, 64))
			if enhancement > 0 {
				fmt.Fprintf(&expression, ` + u("seconds") * %s`, strconv.FormatFloat(enhancement/rate, 'f', -1, 64))
			}
			expression.WriteByte(')')
			if !last {
				expression.WriteString(" :\n")
			}
		}
	}
	return expression.String()
}
