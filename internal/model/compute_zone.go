package model

// 算力域与数据分级（迁移 000141，docs/design/routing-rules-and-channel-strategies.md §2.1）：
// 渠道上的两个标签。空串 = 未标记，存量渠道都是空串。
const (
	// ComputeZoneInternalOwned 自有算力：企业自己的 GPU 资源池或算力调度平台。
	ComputeZoneInternalOwned = "internal_owned"
	// ComputeZoneExternalCloud 外部算力：外部模型服务。
	ComputeZoneExternalCloud = "external_cloud"
)

var computeZones = map[string]bool{
	"":                       true,
	ComputeZoneInternalOwned: true,
	ComputeZoneExternalCloud: true,
}

// ValidComputeZone reports whether z is a compute zone the routing rules may
// pin (the empty label included).
func ValidComputeZone(z string) bool { return computeZones[z] }

// 数据分级：这条通道允许处理的最高级别。只登记和展示，不参与选路。
const (
	DataClassificationPublic       = "public"
	DataClassificationInternal     = "internal"
	DataClassificationConfidential = "confidential"
	DataClassificationSecret       = "secret"
)

var dataClassifications = map[string]bool{
	"":                             true,
	DataClassificationPublic:       true,
	DataClassificationInternal:     true,
	DataClassificationConfidential: true,
	DataClassificationSecret:       true,
}

// ValidDataClassification reports whether c is a data classification label
// (the empty label included).
func ValidDataClassification(c string) bool { return dataClassifications[c] }
