package admin

import (
	"time"

	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// manageableKeys 圈定当前会话有权管理的 Key。org=0 表示无租户作用域（社区/Pro
// 单租户的 admin 上下文，或企业平台 admin 的全局视角），不过滤组织——与
// providers.go 列表查询的 org=0 惯例一致；org>0 精确到租户。
//
// 护栏规则按 Key 限定范围的那一半（GuardrailHandler.setScope、回滚时的
// widensKeyScope）随护栏管理面搬到了商业 overlay；这里留的是不依赖那套
// 管理面的部分：旁路检测服务建接入凭证时校验所选 Key。
func manageableKeys(c *gin.Context, db *gorm.DB, org int64) *gorm.DB {
	q := db.WithContext(c.Request.Context()).Model(&model.APIKey{}).Where("status = 1 AND (expires_at IS NULL OR expires_at > ?)", time.Now())
	if org > 0 {
		q = q.Where("org_id = ?", org)
	}
	permission := db.Model(&model.RolePermission{}).Select("1").Where("role_id=? AND action=?", GetRoleID(c), "key:update")
	q = q.Where("EXISTS (?)", permission)
	if !IsAdmin(c) {
		user := GetUserID(c)
		teams := db.Model(&model.TeamMember{}).Select("team_id").Where("user_id = ?", user)
		q = q.Where("(team_id IS NULL AND created_by_id = ?) OR team_id IN (?)", user, teams)
	}
	return q
}

// CanBindGuardKey 验证接入凭证管理者所选 Key 的组织和管理范围。
func CanBindGuardKey(c *gin.Context, db *gorm.DB, org, id int64) bool {
	var n int64
	return id > 0 && manageableKeys(c, db, org).Where("id=?", id).Count(&n).Error == nil && n == 1
}
