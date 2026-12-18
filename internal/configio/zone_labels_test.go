package configio

import (
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The two routing labels (000141 §2.1) travel with the provider across an
// export → import round trip; an unknown label is a per-record import error
// that names the provider and skips it, like any other invalid value.
func TestProviderLabels_RoundTrip(t *testing.T) {
	src := setupConfigioDB(t)
	require.NoError(t, src.Create(&model.Provider{
		Name: "local-gpu", DisplayName: "Owned", AdapterType: "openai_compatible",
		BaseURL: "https://gpu.internal/v1", APIKey: "sk-plain", Status: 1,
		ComputeZone: "internal_owned", DataClassification: "confidential",
	}).Error)
	require.NoError(t, src.Create(&model.Provider{
		Name: "cloud", DisplayName: "Cloud", AdapterType: "openai_compatible",
		BaseURL: "https://api.cloud.com/v1", APIKey: "sk-plain", Status: 1,
	}).Error)

	bundle, warns, err := BuildBundle(src, nil)
	require.NoError(t, err)
	require.Empty(t, warns)
	require.Len(t, bundle.Providers, 2)
	assert.Equal(t, "internal_owned", bundle.Providers[0].ComputeZone)
	assert.Equal(t, "confidential", bundle.Providers[0].DataClassification)
	assert.Equal(t, "", bundle.Providers[1].ComputeZone, "unlabeled provider exports empty")

	dst := setupConfigioDB(t)
	report, err := ApplyBundle(dst, nil, bundle, false)
	require.NoError(t, err)
	require.Empty(t, report.Errors)
	assert.Equal(t, 2, report.Created.Providers)

	var labeled model.Provider
	require.NoError(t, dst.Where("name = ?", "local-gpu").First(&labeled).Error)
	assert.Equal(t, "internal_owned", labeled.ComputeZone)
	assert.Equal(t, "confidential", labeled.DataClassification)
	var unlabeled model.Provider
	require.NoError(t, dst.Where("name = ?", "cloud").First(&unlabeled).Error)
	assert.Equal(t, "", unlabeled.ComputeZone)
	assert.Equal(t, "", unlabeled.DataClassification)
}

func TestApplyBundle_UnknownLabelsRejected(t *testing.T) {
	dst := setupConfigioDB(t)
	report, err := ApplyBundle(dst, nil, &ExportBundle{
		Version: BundleVersion,
		Providers: []ProviderExport{
			{Name: "bad-zone", DisplayName: "B", AdapterType: "openai_compatible", BaseURL: "https://x", APIKey: "sk-plain", Status: 1,
				ComputeZone: "on_prem"},
			{Name: "bad-class", DisplayName: "C", AdapterType: "openai_compatible", BaseURL: "https://x", APIKey: "sk-plain", Status: 1,
				DataClassification: "top_secret"},
		},
	}, false)
	require.NoError(t, err)
	require.Len(t, report.Errors, 2)
	assert.Contains(t, report.Errors[0], `provider "bad-zone" compute_zone`)
	assert.Contains(t, report.Errors[1], `provider "bad-class" data_classification`)
	assert.Equal(t, 0, report.Created.Providers, "a rejected provider is not created")
	var cnt int64
	dst.Model(&model.Provider{}).Count(&cnt)
	assert.EqualValues(t, 0, cnt)
}
