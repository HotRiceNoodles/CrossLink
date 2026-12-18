package model

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// 路由决策模型（000144）：三张表、账本两列、两个动作位，在真实迁移链上建起来并回滚干净。
func TestRoutingClassifiersMigration(t *testing.T) {
	pg, m := pgAtVersion(t, 143)
	db := pg.DB

	insertUsageLog(t, db, "clf-1", "", "")
	require.False(t, db.Migrator().HasTable("routing_classifiers"))

	require.NoError(t, m.Steps(1), "000144 up must apply on the pre-migration shape")

	for _, table := range []string{"routing_classifiers", "routing_classifier_samples", "routing_classifier_evals"} {
		require.True(t, db.Migrator().HasTable(table), table)
	}
	require.True(t, db.Migrator().HasColumn("usage_logs", "classifier_id"))
	require.True(t, db.Migrator().HasColumn("usage_logs", "classifier_detail"))

	// A row written before the migration reads back the column defaults:
	// not classified.
	var row struct {
		ClassifierID     int64
		ClassifierDetail *string
	}
	require.NoError(t, db.Raw(`SELECT classifier_id, classifier_detail::text FROM usage_logs WHERE request_id = 'clf-1'`).Scan(&row).Error)
	require.Zero(t, row.ClassifierID)
	require.Nil(t, row.ClassifierDetail)

	// A classifier starts in shadow mode with the documented defaults; the
	// checks refuse what validation refuses.
	require.NoError(t, db.Exec(`INSERT INTO routing_classifiers (name, labels) VALUES ('mig-clf', '{"task_type": ["coding"]}')`).Error)
	var clf struct {
		Mode       string
		TimeoutMS  int
		SampleRate float64
		MaxSamples int
	}
	require.NoError(t, db.Raw(`SELECT mode, timeout_ms, sample_rate, max_samples FROM routing_classifiers WHERE name = 'mig-clf'`).Scan(&clf).Error)
	require.Equal(t, ClassifierModeShadow, clf.Mode)
	require.Equal(t, ClassifierDefaultTimeoutMS, clf.TimeoutMS)
	require.Zero(t, clf.SampleRate)
	require.Equal(t, ClassifierDefaultSamples, clf.MaxSamples)
	require.Error(t, db.Exec(`INSERT INTO routing_classifiers (name, mode) VALUES ('mig-bad-mode', 'live')`).Error, "only the two modes are stored")
	require.Error(t, db.Exec(`INSERT INTO routing_classifiers (name, timeout_ms) VALUES ('mig-bad-timeout', 10)`).Error, "the timeout is bounded")
	require.Error(t, db.Exec(`INSERT INTO routing_classifiers (name) VALUES ('mig-clf')`).Error, "the name is unique per scope")
	require.NoError(t, db.Exec(`INSERT INTO routing_classifiers (org_id, name) VALUES (7, 'mig-clf')`).Error, "another scope may reuse it")

	// Samples and evals hang off the classifier.
	require.NoError(t, db.Exec(`INSERT INTO routing_classifier_samples (classifier_id, org_id, model, prompt, gold, predicted)
		VALUES (1, 0, 'glm-5', 'refactor this', '{"task_type": "coding"}', '{"task_type": {"value": "coding", "confidence": 0.9}}')`).Error)
	require.NoError(t, db.Exec(`INSERT INTO routing_classifier_evals (classifier_id, label_key, status, samples, correct, accuracy)
		VALUES (1, 'task_type', 'done', 1, 1, 1)`).Error)

	for _, role := range []string{"admin", "org_admin"} {
		var granted int64
		require.NoError(t, db.Raw(`SELECT COUNT(*) FROM role_permissions rp JOIN roles r ON r.id = rp.role_id
			WHERE r.name = ? AND rp.action IN ('routing_classifier:list', 'routing_classifier:manage')`, role).Scan(&granted).Error)
		require.Equal(t, int64(2), granted, role)
	}

	require.NoError(t, m.Steps(-1), "000144 down must apply cleanly")
	for _, table := range []string{"routing_classifiers", "routing_classifier_samples", "routing_classifier_evals"} {
		require.False(t, db.Migrator().HasTable(table), table)
	}
	require.False(t, db.Migrator().HasColumn("usage_logs", "classifier_id"))
	require.False(t, db.Migrator().HasColumn("usage_logs", "classifier_detail"))
	var left int64
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM role_permissions WHERE action IN ('routing_classifier:list', 'routing_classifier:manage')`).Scan(&left).Error)
	require.Zero(t, left)
}
