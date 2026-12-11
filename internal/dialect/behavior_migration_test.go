package dialect

// behavior 迁移回归（行为基线防护 M1+M2，docs/plans/2026-11-19-behavior-baseline-defense.md
// 冻结 v4.0；M3 指纹候选库 000101）。与 TestGuardTablesMigration 同一纪律：在一次性
// PostgreSQL 库上用 golang-migrate 按链的真实顺序执行到链尾新表，再验证结构。
//
//   - fresh install：全链到 101 干净通过（M1 四表 + M2 台账/容忍度 + M3 指纹表）；
//   - gorm 模型 parity：经 model 包结构写入/读回；
//   - 唯一键语义：rollup 的 (entity,metric,bucket)、已见集的 (entity,kind,category)、
//     台账的 (fingerprint,merge_bucket)、容忍度的 (entity,metric) 冲突必须被拒绝；
//   - rollback/re-upgrade：链尾对（behavior_fingerprints）down 只删 M3 表，
//     M1/M2 六表必须仍在；up 重建后可再写。

import (
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/require"
)

// behaviorFingerprintsVersion is the M3 migration at the tail of the behavior batch.
const behaviorFingerprintsVersion = 101

func TestBehaviorTablesMigration(t *testing.T) {
	c := pgChainAt(t, behaviorFingerprintsVersion)
	db := c.db

	// 模型 parity：rollup（直方图 JSON）+ 快照 + 已见集写入读回。
	now := time.Now().UTC().Truncate(time.Hour)
	hist := `[[79,10],[103,2]]`
	num, den := 12.0, 12.0
	rl := &model.BehaviorRollup{
		EntityType: "key", EntityID: 1, Metric: "latency", Granularity: "day",
		BucketTs: now, ValueHist: &hist, SampleCount: 12,
	}
	require.NoError(t, db.Create(rl).Error, "insert rollup")
	var gotRl model.BehaviorRollup
	require.NoError(t, db.Where("entity_type = ? AND entity_id = ?", "key", 1).First(&gotRl).Error, "read back rollup")
	if gotRl.Granularity != "day" || gotRl.ValueHist == nil || *gotRl.ValueHist != hist {
		t.Fatalf("rollup parity: %+v", gotRl)
	}

	rate := &model.BehaviorRollup{
		EntityType: "key", EntityID: 1, Metric: "request_rate", Granularity: "hour",
		BucketTs: now, ValueNum: &num, ValueDen: &den, SampleCount: 12,
	}
	require.NoError(t, db.Create(rate).Error, "insert request_rate rollup")
	// 唯一键：(entity, metric, bucket) 重复必须被拒绝。
	dup := &model.BehaviorRollup{
		EntityType: "key", EntityID: 1, Metric: "request_rate", Granularity: "hour",
		BucketTs: now, SampleCount: 1,
	}
	require.Error(t, db.Create(dup).Error, "duplicate (entity, metric, bucket_ts) rollup must be rejected")

	bl := &model.BehaviorBaseline{
		EntityType: "key", EntityID: 1, Metric: "request_rate", BucketKey: "9",
		P50: 10, P90: 20, P99: 25, EWMA: 11, EWMAVar: 4, ObsCount: 14,
		WindowStart: now.Add(-28 * 24 * time.Hour), WindowEnd: now,
		ModelVersion: 1, ComputedAt: now,
	}
	require.NoError(t, db.Create(bl).Error, "insert baseline")

	seen := &model.BehaviorSeenCategory{
		EntityType: "key", EntityID: 1, Kind: "model", Category: "gpt-x",
		FirstSeenAt: now, LastSeenAt: now,
	}
	require.NoError(t, db.Create(seen).Error, "insert seen category")
	require.Error(t, db.Create(&model.BehaviorSeenCategory{
		EntityType: "key", EntityID: 1, Kind: "model", Category: "gpt-x",
		FirstSeenAt: now, LastSeenAt: now,
	}).Error, "duplicate (entity, kind, category) must be rejected")

	lock := &model.BehaviorJobLock{Job: "behavior_hourly", OwnerToken: "owner-a", Fence: 1, LeaseUntil: now.Add(time.Minute)}
	require.NoError(t, db.Create(lock).Error, "insert job lock")
	require.Error(t, db.Create(&model.BehaviorJobLock{Job: "behavior_hourly", OwnerToken: "owner-b", LeaseUntil: now}).Error, "duplicate job PK must be rejected")

	// M2：台账 + 容忍度。合并唯一键 (fingerprint, merge_bucket) 只作并发兜底（D16）。
	ev := &model.BehaviorAnomaly{
		EventFingerprint: "fp-test-1", MergeBucket: now.Unix() / 14400,
		EntityType: "key", EntityID: 1, Score: 88, ScorePeak: 88, Band: "anomalous",
		BaselineModelVer: 1, FirstSeenAt: now, LastHitAt: now, HitCount: 1,
		WindowStart: now, WindowEnd: now.Add(time.Hour), Status: "open",
	}
	require.NoError(t, db.Create(ev).Error, "insert anomaly")
	require.Error(t, db.Create(&model.BehaviorAnomaly{
		EventFingerprint: "fp-test-1", MergeBucket: now.Unix() / 14400,
		EntityType: "key", EntityID: 1, FirstSeenAt: now, LastHitAt: now,
		WindowStart: now, WindowEnd: now, Status: "open",
	}).Error, "duplicate (fingerprint, merge_bucket) must be rejected")
	tol := &model.BehaviorTolerance{EntityType: "key", EntityID: 1, Metric: "request_rate", Multiplier: 1.5, LastFeedbackAt: now}
	require.NoError(t, db.Create(tol).Error, "insert tolerance")
	require.Error(t, db.Create(&model.BehaviorTolerance{EntityType: "key", EntityID: 1, Metric: "request_rate", LastFeedbackAt: now}).Error, "duplicate (entity, metric) tolerance must be rejected")

	// M3：指纹候选库——(entity, dimension_set) 唯一去重。
	fpdims := "request_rate,tokens"
	fp := &model.BehaviorFingerprint{
		EntityType: "key", EntityID: 1, DimensionSet: fpdims,
		Template: `[{"metric":"request_rate","s":100}]`, HitCount: 1, Status: "candidate",
	}
	require.NoError(t, db.Create(fp).Error, "insert fingerprint")
	require.Error(t, db.Create(&model.BehaviorFingerprint{
		EntityType: "key", EntityID: 1, DimensionSet: fpdims,
		Template: `[]`, Status: "candidate",
	}).Error, "duplicate (entity, dimension_set) fingerprint must be rejected")

	// Rollback：链尾对（behavior_fingerprints）down 只删 M3 表——M1/M2 六表必须
	// 仍在（链式回滚语义）；re-up 后可再写。
	c.steps(t, -1)
	require.False(t, db.Migrator().HasTable("behavior_fingerprints"), "behavior_fingerprints still present after down")
	for _, table := range []string{"behavior_rollups", "behavior_baselines", "behavior_job_locks", "behavior_seen_categories", "behavior_anomalies", "behavior_tolerances"} {
		require.True(t, db.Migrator().HasTable(table), "%s must survive the M3 pair's down", table)
	}
	c.steps(t, 1)
	require.NoError(t, db.Create(&model.BehaviorFingerprint{
		EntityType: "org", EntityID: 10, DimensionSet: "cost",
		Template: `[{"metric":"cost","s":70}]`, HitCount: 1, Status: "candidate",
	}).Error, "insert fingerprint after re-up")
}
