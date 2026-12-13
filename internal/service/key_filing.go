package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
)

// Filing is the project and application a key is filed under. Usage rows copy
// both from the key, so they name the work the spend belongs to.
var (
	ErrProjectUnavailable     = errors.New("project is missing, deleted or disabled")
	ErrApplicationUnavailable = errors.New("application is missing, deleted or disabled")
	ErrFilingMismatch         = errors.New("application does not belong to the project")
	ErrFilingCrossOrg         = errors.New("project or application belongs to another organization")
)

// FileKey sets a key's project and application from what a create or update
// request asked for. Both nil means the request said nothing and the key is
// left as it is. The application follows the project: a given application
// supplies the project, a project given without an application files the key
// under the project alone, and 0 clears. Either row must be active and belong
// to the key's own organization.
func (s *KeyService) FileKey(ctx context.Context, key *model.APIKey, projectID, applicationID *int64) error {
	if projectID == nil && applicationID == nil {
		return nil
	}
	project, application, err := s.resolveFiling(ctx, key.OrgID, projectID, applicationID)
	if err != nil {
		return err
	}
	key.ProjectID, key.ApplicationID = project, application
	return nil
}

// resolveFiling returns the pair to store for a requested filing.
func (s *KeyService) resolveFiling(ctx context.Context, orgID *int64, projectID, applicationID *int64) (*int64, *int64, error) {
	if filingCleared(projectID) && filingCleared(applicationID) {
		return nil, nil, nil
	}
	ownOrg := func(rowOrgID int64) error {
		if orgID == nil || *orgID != rowOrgID {
			return ErrFilingCrossOrg
		}
		return nil
	}

	if !filingCleared(applicationID) {
		var app model.Application
		switch err := s.db.WithContext(ctx).Where("id = ?", *applicationID).First(&app).Error; {
		case errors.Is(err, gorm.ErrRecordNotFound):
			return nil, nil, ErrApplicationUnavailable
		case err != nil:
			return nil, nil, fmt.Errorf("load application: %w", err)
		}
		if err := ownOrg(app.OrgID); err != nil {
			return nil, nil, err
		}
		if app.Status != 1 {
			return nil, nil, ErrApplicationUnavailable
		}
		if !filingCleared(projectID) && *projectID != app.ProjectID {
			return nil, nil, ErrFilingMismatch
		}
		return &app.ProjectID, applicationID, nil
	}

	var project model.Project
	switch err := s.db.WithContext(ctx).Where("id = ?", *projectID).First(&project).Error; {
	case errors.Is(err, gorm.ErrRecordNotFound):
		return nil, nil, ErrProjectUnavailable
	case err != nil:
		return nil, nil, fmt.Errorf("load project: %w", err)
	}
	if err := ownOrg(project.OrgID); err != nil {
		return nil, nil, err
	}
	if project.Status != 1 {
		return nil, nil, ErrProjectUnavailable
	}
	return projectID, nil, nil
}

// filingCleared reports whether an optional id is absent or 0, either of which
// asks for none.
func filingCleared(id *int64) bool {
	return id == nil || *id == 0
}
