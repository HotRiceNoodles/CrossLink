package model

import (
	"encoding/json"
	"math"
	"strconv"
	"time"

	"gorm.io/datatypes"
)

// Compute sources (docs/design/compute-pool-adapter.md).
const (
	ComputeSourceKubernetes = "kubernetes" // the cluster's own API, read over its REST endpoints
	ComputeSourceHTTPJSON   = "http_json"  // any platform that lists its endpoints as JSON
)

// ComputeSyncStatus is how the last sync of a source went.
const (
	ComputeSyncNever   = ""        // has not run yet
	ComputeSyncOK      = "ok"      // every endpoint discovered and registered
	ComputeSyncPartial = "partial" // some endpoints were skipped (SSRF policy, no model catalog)
	ComputeSyncError   = "error"   // the platform could not be read
)

// ValidComputeSourceKinds lists what kind a ComputeSource can be.
var ValidComputeSourceKinds = map[string]bool{
	ComputeSourceKubernetes: true,
	ComputeSourceHTTPJSON:   true,
}

// ComputeSource is a scheduling platform the gateway reads its own compute from:
// a Kubernetes cluster, or anything that lists its inference endpoints as JSON.
// The gateway never dispatches on it — it discovers the inference endpoints,
// registers each as an internal-owned channel, and keeps a snapshot of the
// pool's capacity for the console. Sync only ever writes the provider rows it
// registered itself: they carry this source's id in extra_config.
type ComputeSource struct {
	ID     int64  `gorm:"primaryKey" json:"id"`
	Name   string `gorm:"size:64;uniqueIndex;not null" json:"name"`
	Kind   string `gorm:"size:32;not null" json:"kind"`
	Status int16  `gorm:"not null;default:1" json:"status"`
	// Config holds the non-secret settings of the kind (namespaces, selectors,
	// the URL template, the JSON field names).
	Config datatypes.JSON `gorm:"not null;default:'{}'" json:"config"`
	// Credential authenticates to the platform (a Kubernetes service-account
	// token, a bearer token for the JSON URL). A secret reference or an
	// encrypted value; never returned.
	Credential string `gorm:"type:text;not null;default:''" json:"-"`
	// EndpointAPIKey is sent to the discovered inference endpoints when they
	// ask for one (a vLLM server started with --api-key).
	EndpointAPIKey string `gorm:"type:text;not null;default:''" json:"-"`
	// ComputeZone is stamped on every channel this source registers.
	ComputeZone string `gorm:"size:32;not null;default:'internal_owned'" json:"compute_zone"`
	// IntervalSec is how often the source is read.
	IntervalSec int        `gorm:"not null;default:60" json:"interval_sec"`
	LastSyncAt  *time.Time `json:"last_sync_at,omitempty"`
	SyncStatus  string     `gorm:"size:16;not null;default:''" json:"sync_status"`
	LastError   string     `gorm:"type:text;not null;default:''" json:"last_error"`
	// Snapshot is what the last sync saw: the pool's nodes and accelerators,
	// the endpoints with their state and the channel each one registered.
	Snapshot  datatypes.JSON `gorm:"not null;default:'{}'" json:"snapshot"`
	CreatedBy string         `gorm:"size:64;not null;default:''" json:"created_by"`
	CreatedAt time.Time      `gorm:"not null" json:"created_at"`
	UpdatedAt time.Time      `gorm:"not null" json:"updated_at"`
}

func (ComputeSource) TableName() string { return "compute_sources" }

// ComputeSourceRefKeys are the extra_config keys a registered channel carries
// to say which source owns it. Sync matches on compute_source_id alone — a
// channel an administrator registered by hand never has it.
const (
	ComputeRefSourceID   = "compute_source_id"
	ComputeRefEndpoint   = "compute_endpoint"    // "<service>.<namespace>" or the endpoint's name
	ComputeRefMisses     = "compute_misses"      // consecutive syncs the endpoint was not seen in
	ComputeRefModelsPath = "compute_models_path" // where the endpoint lists its models
)

// ComputeManagedProvider reports whether a provider row was registered by a
// compute source, by which one and for which endpoint: its fields are kept in
// step with the platform, so the admin API refuses to edit or delete it.
func ComputeManagedProvider(extraConfig datatypes.JSON) (sourceID int64, endpoint string, managed bool) {
	if len(extraConfig) == 0 {
		return 0, "", false
	}
	var ref map[string]any
	if json.Unmarshal(extraConfig, &ref) != nil {
		return 0, "", false
	}
	var id int64
	switch v := ref[ComputeRefSourceID].(type) {
	case float64:
		if v <= 0 || v != math.Trunc(v) {
			return 0, "", false
		}
		id = int64(v)
	case string:
		parsed, err := strconv.ParseInt(v, 10, 64)
		if err != nil || parsed <= 0 {
			return 0, "", false
		}
		id = parsed
	default:
		return 0, "", false
	}
	name, _ := ref[ComputeRefEndpoint].(string)
	return id, name, true
}

// ComputeManagedMisses is how many syncs in a row a managed channel's endpoint
// went unseen on its platform.
func ComputeManagedMisses(extraConfig datatypes.JSON) int {
	var ref map[string]any
	if json.Unmarshal(extraConfig, &ref) != nil {
		return 0
	}
	misses, _ := ref[ComputeRefMisses].(float64)
	return int(misses)
}
