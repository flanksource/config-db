package db

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/smithy-go/ptr"
	jsonpatch "github.com/evanphx/json-patch"
	"github.com/flanksource/commons/collections"
	"github.com/flanksource/commons/logger"
	"github.com/flanksource/commons/text"
	"github.com/flanksource/commons/timer"
	cUtils "github.com/flanksource/commons/utils"
	"github.com/flanksource/duty"
	dutyContext "github.com/flanksource/duty/context"
	dutydb "github.com/flanksource/duty/db"
	dutyModels "github.com/flanksource/duty/models"
	"github.com/flanksource/gomplate/v3"
	"github.com/flanksource/is-healthy/events"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/patrickmn/go-cache"
	"github.com/pkg/errors"
	"github.com/robfig/cron/v3"
	"github.com/samber/lo"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/flanksource/config-db/api"
	v1 "github.com/flanksource/config-db/api/v1"
	pkgChanges "github.com/flanksource/config-db/changes"
	"github.com/flanksource/config-db/db/models"
	"github.com/flanksource/config-db/scrapers/changes"
	"github.com/flanksource/config-db/utils"
)

const configItemsBulkInsertSize = 200

// parentCache stores child -> parent relationship
// derived from children lookup hooks.
//
// This is to cater to cases where only the parent has the knowledge of its direct child.
// During incremental scrape, the child can look into this cache to find its parent
// (that would have been set in a full scape).

var ParentCache = cache.New(time.Hour*24, time.Hour*24)

func deleteChangeHandler(ctx api.ScrapeContext, change v1.ChangeResult) error {
	var deletedAt any
	if change.CreatedAt != nil && !change.CreatedAt.IsZero() {
		deletedAt = change.CreatedAt
	} else {
		deletedAt = gorm.Expr("NOW()")
	}

	configs := []models.ConfigItem{}
	tx := ctx.DB().Model(&configs).
		Clauses(clause.Returning{Columns: []clause.Column{{Name: "id"}}}).
		Where("type = ? and external_id  @> ?", change.ConfigType, pq.StringArray{v1.NormalizeExternalID(change.ExternalID)}).
		Update("deleted_at", deletedAt)

	if tx.Error != nil {
		return errors.Wrapf(tx.Error, "unable to delete config item %s/%s", change.ConfigType, change.ExternalID)
	}
	if tx.RowsAffected == 0 || len(configs) == 0 {
		if ctx.PropertyOn(false, "log.missing") {
			ctx.Logger.V(2).Infof("attempt to delete non-existent config item %s/%s: %v", change.ConfigType, change.ExternalID, change.Details)
		}
		return nil
	}

	ctx.Logger.V(3).Infof("deleted %s from change %s", configs[0].ID, change)
	return nil
}

func stringEqual(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func mapStringEqual(a, b map[string]string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if (b)[k] != v {
			return false
		}
	}
	return true
}

func mapEqual(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func updateCI(ctx api.ScrapeContext, summary *v1.ScrapeSummary, result *v1.ScrapeResult, ci, existing *models.ConfigItem) (bool, []*models.ConfigChange, error) {
	ci.ID = existing.ID
	updates := make(map[string]any)
	changes := make([]*models.ConfigChange, 0)

	isDeleted := existing.DeletedAt == nil && ci.DeletedAt != nil

	if lo.FromPtr(ci.DeletedAt) != lo.FromPtr(existing.DeletedAt) {
		updates["deleted_at"] = ci.DeletedAt
		updates["delete_reason"] = ci.DeleteReason
	} else if existing.DeletedAt != nil && ci.DeletedAt == nil {
		// item was previously deleted but is now being restored
		updates["deleted_at"] = gorm.Expr("NULL")
		updates["delete_reason"] = gorm.Expr("NULL")
	}

	changeResult, err := generateDiffChange(ctx, *ci, *existing)
	if err != nil {
		ctx.Errorf("[%s] failed to check for changes: %v", ci, err)
	} else if changeResult != nil {
		if ctx.Logger.V(5).Enabled() {
			ctx.Logger.V(5).Infof("[%s/%s] detected changes %v", ci.Type, ci.ExternalID[0], lo.FromPtr(changeResult.Diff))
		} else {
			ctx.Logger.V(3).Infof("[%s/%s] detected changes", ci.Type, ci.ExternalID[0])

		}
		result.Changes = []v1.ChangeResult{*changeResult}
		if chResult, err := extractChanges(ctx, result, ci); err != nil {
			return false, nil, err
		} else {
			changes = append(changes, chResult.newChanges...)
		}

		if lo.IsEmpty(ci.Config) || lo.FromPtr(ci.Config) == "null" {
			ctx.Warnf("config is empty, skipping update: %s", *ci)
			return false, nil, nil
		}
		updates["config"] = *ci.Config
		updates["updated_at"] = gorm.Expr("NOW()")
	}

	if ci.ConfigClass != existing.ConfigClass {
		updates["config_class"] = ci.ConfigClass
	}
	if !stringEqual(ci.Source, existing.Source) {
		updates["source"] = ci.Source
	}
	if ci.Type != existing.Type {
		updates["type"] = ci.Type
	}
	if !stringEqual(ci.Status, existing.Status) {
		updates["status"] = ci.Status
	}
	if !stringEqual(ci.Description, existing.Description) {
		updates["description"] = ci.Description
	}
	if ci.Ready != existing.Ready {
		updates["ready"] = ci.Ready
	}
	if lo.FromPtr(ci.Health) != lo.FromPtr(existing.Health) {
		if lo.FromPtr(ci.Health) == "" {
			updates["health"] = dutyModels.HealthUnknown
		} else {
			updates["health"] = ci.Health
		}
	}
	if !stringEqual(ci.Name, existing.Name) {
		updates["name"] = ci.Name
	}

	if !stringEqual(ci.ParentID, existing.ParentID) {
		updates["parent_id"] = ci.ParentID
	}

	if ci.Path != existing.Path {
		updates["path"] = ci.Path
	}

	if !ci.CreatedAt.IsZero() && !ci.CreatedAt.Equal(existing.CreatedAt) {
		updates["created_at"] = ci.CreatedAt
	}

	// Order of externalID matters
	if !slices.Equal(ci.ExternalID, existing.ExternalID) {
		updates["external_id"] = ci.ExternalID
	}
	if !mapStringEqual(lo.FromPtr(ci.Labels), lo.FromPtr(existing.Labels)) {
		updates["labels"] = ci.Labels
	}
	if !mapStringEqual(existing.Tags, ci.Tags) {
		updates["tags"] = ci.Tags
	}

	// This could happen when kubernetes scrapers are replaced and scrape
	// same config items
	if lo.FromPtr(existing.ScraperID) != lo.FromPtr(ci.ScraperID) {
		updates["scraper_id"] = ci.ScraperID
		summary.AddWarning(ci.Type, fmt.Sprintf("updated scraper_id of config[%s] from %s to %s", ci, existing.ScraperID, ci.ScraperID))
	}

	if ci.Properties != nil && len(*ci.Properties) > 0 && (existing.Properties == nil || !mapEqual(ci.Properties.AsMap(), existing.Properties.AsMap())) {
		updates["properties"] = *ci.Properties
	}

	if len(updates) == 0 {
		return false, changes, nil
	}

	if err := ctx.DutyContext().DB().Model(ci).Updates(updates).Error; err != nil {
		return false, nil, errors.Wrapf(dutydb.ErrorDetails(err), "unable to update config item: %s", ci)
	}

	if isDeleted {
		ctx.Counter("scraper_deleted",
			"scraper_id", ctx.ScraperID(),
			"kind", ci.Type,
			"reason", string(ci.DeleteReason),
		).Add(1)
	}

	return true, changes, nil
}

func shouldExcludeChange(ctx api.ScrapeContext, result *v1.ScrapeResult, changeResult v1.ChangeResult) (bool, error) {
	exclusions := result.BaseScraper.Transform.Change.Exclude

	env := changeResult.AsMap()
	env["config"] = result.Config
	configID := lo.CoalesceOrEmpty(lo.FromPtr(result.ConfigID), changeResult.ConfigID)
	var confObj *models.ConfigItem
	var err error
	if configID != "" {
		confObj, err = ctx.TempCache().Get(ctx, configID)
	} else if changeResult.ExternalID != "" {
		confObj, err = ctx.TempCache().Find(ctx, v1.ExternalID{
			ConfigType: changeResult.ConfigType,
			ExternalID: changeResult.ExternalID,
			ScraperID:  changeResult.ScraperID,
		})
	}
	if err != nil && ctx.PropertyOn(true, "log.changes.unmatched") {
		ctx.Errorf("error finding config object with id[%s] for change exclusion: %v", lo.CoalesceOrEmpty(configID, changeResult.ExternalID), err)
	} else if confObj != nil {
		env["config_item"] = confObj.AsMap()
		if confObj.Config != nil && env["config"] == nil {
			// In some cases, we might just get the change result but not the config
			// so we fetch config here
			env["config"] = lo.FromPtr(confObj.Config)
		}
	}

	for _, expr := range exclusions {
		tpl := gomplate.Template{
			Expression: expr,
			CacheKey:   "db.change.exclusion:" + expr,
			CacheTime:  utils.RandomDurationBetween(24*time.Hour, 36*time.Hour),
		}
		if res, err := ctx.RunTemplate(tpl, env); err != nil {
			return false, fmt.Errorf("[%s] change exclusion expression failed (%s): %w", changeResult, expr, err)
		} else if skipChange, err := strconv.ParseBool(res); err != nil {
			return false, fmt.Errorf("change exclusion expression(%s) didn't evaluate to a boolean: %w", expr, err)
		} else if skipChange {
			return true, nil
		}
	}

	return false, nil
}

type extractChangesResult struct {
	newChanges      []*models.ConfigChange
	changesToUpdate []*models.ConfigChange
	changeSummary   v1.ChangeSummary
	orphanedChanges []v1.ChangeResult
	// fkErrorChanges  []v1.ChangeResult
}

func extractChanges(ctx api.ScrapeContext, result *v1.ScrapeResult, ci *models.ConfigItem) (*extractChangesResult, error) {
	var (
		changeSummary   v1.ChangeSummary
		orphanedChanges []v1.ChangeResult

		newOnes = []*models.ConfigChange{}
		updates = []*models.ConfigChange{}
	)
	logUnmatched := ctx.PropertyOn(true, "log.changes.unmatched")

	logExclusions := ctx.PropertyOn(false, "log.exclusions")

	if err := changes.ProcessRules(ctx, result, ci, result.BaseScraper.Transform.Change.Mapping...); err != nil {
		ctx.JobHistory().AddError(fmt.Sprintf("error running change mapping transformation: %v", err))
	}

	result.Changes = append(result.Changes, processMoveUpCopyUp(ctx, result, ci)...)
	result.Changes = append(result.Changes, processCopyMove(ctx, result, ci)...)

	for i := range result.Changes {
		changeResult := &result.Changes[i]
		if changeResult.Action == v1.Ignore {
			resolveChange(changeResult, string(v1.Ignore), changeResult.ConfigID)
			changeSummary.AddIgnoredByAction(string(changeResult.Action), changeResult.ChangeType)
			continue
		}

		if exclude, err := shouldExcludeChange(ctx, result, *changeResult); err != nil {
			ctx.JobHistory().AddError(fmt.Sprintf("error running change exclusion: %v", err))
		} else if exclude {
			changeSummary.AddIgnored(changeResult.ChangeType)
			if logExclusions {
				ctx.Logger.V(3).Infof("excluded change: %v", changeResult)
			}
			continue
		}

		if changeResult.ConfigID != "" {
			if _, ok := OrphanCache.Get(changeResult.ConfigID); ok {
				changeSummary.AddOrphaned(changeResult.ChangeType, changeResult.ConfigID)
				orphanedChanges = append(orphanedChanges, *changeResult)
				continue
			}
		}

		if changeResult.ExternalID != "" {
			if _, ok := OrphanCache.Get(changeResult.ExternalID); ok {
				changeSummary.AddOrphaned(changeResult.ChangeType, changeResult.ExternalID)
				orphanedChanges = append(orphanedChanges, *changeResult)
				continue
			}
		}

		if changeResult.Action == v1.Delete {
			resolveChange(changeResult, string(v1.Delete), changeResult.ConfigID)
			if err := deleteChangeHandler(ctx, *changeResult); err != nil {
				return nil, fmt.Errorf("failed to delete config from change: %w", err)
			}
		}

		change := models.NewConfigChangeFromV1(*result, *changeResult)
		if fingerprint, err := pkgChanges.Fingerprint(change); err != nil {
			logger.Errorf("failed to fingerprint change: %v", err)
		} else if fingerprint != "" {
			change.Fingerprint = &fingerprint
		}

		if change.CreatedBy != nil {
			person, err := FindPersonByEmail(ctx, ptr.ToString(change.CreatedBy))
			if err != nil {
				return nil, fmt.Errorf("error finding person by email: %w", err)
			} else if person != nil {
				change.CreatedBy = ptr.String(person.ID.String())
			} else {
				change.ExternalCreatedBy = change.CreatedBy
				change.CreatedBy = nil
			}
		}

		if change.ConfigID == "" {
			if change.GetExternalID().IsEmpty() && ci != nil {
				change.ConfigID = ci.ID
			} else if !change.GetExternalID().IsEmpty() {
				if ci, err := ctx.TempCache().FindExternalID(ctx, change.GetExternalID()); err != nil {
					return nil, fmt.Errorf("failed to get config from change (externalID=%s): %w", change.GetExternalID(), err)
				} else if ci != "" {
					change.ConfigID = ci
				}
			}
		}

		if change.Severity == "" && change.ChangeType != v1.ChangeTypeDiff {
			change.Severity = events.GetSeverity(change.ChangeType)
		}

		if change.ConfigID == "" {
			// Some scrapers can generate changes for config items that don't exist on our db.
			// Example: Cloudtrail scraper reporting changes for a resource that has been excluded.
			missingID := changeResult.ConfigID
			if missingID == "" {
				missingID = changeResult.ExternalID
			}
			if missingID == "" {
				missingID = change.ExternalID
			}
			changeSummary.AddOrphaned(changeResult.ChangeType, missingID)
			orphanedChanges = append(orphanedChanges, *changeResult)

			if change.ExternalID != "" {
				OrphanCache.Set(change.ExternalID, true)
			}

			if logUnmatched {
				ctx.Logger.V(2).Infof("change doesn't have an associated config (type=%s source=%s external_id=%s)", change.ChangeType, change.Source, change.GetExternalID())
			}

			continue
		}

		if changeResult.UpdateExisting {
			updates = append(updates, change)
		} else {
			newOnes = append(newOnes, change)
		}
	}

	return &extractChangesResult{
		newChanges:      newOnes,
		changesToUpdate: updates,
		changeSummary:   changeSummary,
		orphanedChanges: orphanedChanges,
	}, nil
}

// validateExistingUsers checks which external user IDs exist in the database
// Returns a set of existing user IDs for efficient lookup
func ValidateExistingUsers(ctx api.ScrapeContext, userIDs []string) (map[uuid.UUID]struct{}, error) {
	if len(userIDs) == 0 {
		return make(map[uuid.UUID]struct{}), nil
	}

	var existingUsers []dutyModels.ExternalUser
	if err := ctx.DB().Select("id").
		Where("id IN (?)", userIDs).
		Where("scraper_id = ?", ctx.ScrapeConfig().GetPersistedID().String()).
		Where("deleted_at IS NULL").
		Find(&existingUsers).Error; err != nil {
		return nil, fmt.Errorf("failed to validate existing users: %w", err)
	}

	existingUserIDs := make(map[uuid.UUID]struct{}, len(existingUsers))
	for _, user := range existingUsers {
		existingUserIDs[user.ID] = struct{}{}
	}

	return existingUserIDs, nil
}

// SaveResults creates or update a configuration with config changes
func SaveResults(ctx api.ScrapeContext, results []v1.ScrapeResult) (v1.ScrapeSummary, error) {
	return saveResults(ctx, results)
}

func syncCRDChanges(ctx api.ScrapeContext, configs []*models.ConfigItem) error {
	for _, config := range configs {
		if !strings.HasPrefix(config.Type, api.MissionControlConfigTypePrefix) {
			continue
		}

		if config.Name == nil || *config.Name == "" || config.Config == nil {
			continue
		}

		ctx.Logger.V(3).Infof("syncing mission control crd: %s", config)

		namespace := ctx.ScrapeConfig().Namespace
		if ns := config.Tags["namespace"]; ns != "" {
			namespace = ns
		}

		var obj unstructured.Unstructured
		if err := obj.UnmarshalJSON([]byte(*config.Config)); err != nil {
			return fmt.Errorf("config (%s) is not a kubernetes resource: %w", *config.Name, err)
		}

		spec, err := json.Marshal(obj.Object["spec"])
		if err != nil {
			return err
		}

		switch strings.TrimPrefix(config.Type, api.MissionControlConfigTypePrefix) {
		case "ScrapeConfig":
			scrapeConfig := dutyModels.ConfigScraper{
				Name:   fmt.Sprintf("%s/%s", namespace, *config.Name),
				Spec:   string(spec),
				Source: dutyModels.SourceCRDSync,
			}

			if parsed, err := uuid.Parse(config.ID); err != nil {
				scrapeConfig.ID = parsed
			}

			if description, _, err := unstructured.NestedString(obj.Object, "spec", "description"); err != nil {
				return err
			} else if description != "" {
				scrapeConfig.Description = description
			}

			if err := ctx.DB().Save(&scrapeConfig).Error; err != nil {
				return err
			}

		case "Playbook":
			playbook := dutyModels.Playbook{
				Namespace: namespace,
				Name:      *config.Name,
				Spec:      spec,
				Source:    dutyModels.SourceCRDSync,
			}

			if title, _, err := unstructured.NestedString(obj.Object, "spec", "title"); err != nil {
				return err
			} else if title != "" {
				playbook.Title = title
			}

			if category, _, err := unstructured.NestedString(obj.Object, "spec", "category"); err != nil {
				return err
			} else if category != "" {
				playbook.Category = category
			}

			if description, _, err := unstructured.NestedString(obj.Object, "spec", "description"); err != nil {
				return err
			} else if description != "" {
				playbook.Description = description
			}

			if parsed, err := uuid.Parse(config.ID); err == nil {
				playbook.ID = parsed
			}

			if err := ctx.DB().Save(&playbook).Error; err != nil {
				return err
			}

		case "Canary":
			canary := dutyModels.Canary{
				Name:      *config.Name,
				Namespace: namespace,
				Spec:      spec,
				Source:    dutyModels.SourceCRDSync,
			}

			if parsed, err := uuid.Parse(config.ID); err != nil {
				canary.ID = parsed
			}

			if err := ctx.DB().Save(&canary).Error; err != nil {
				return err
			}

		case "Notification", "Connection":
			ctx.Logger.Warnf("CRDSync doesn't support notifications and connections")
		}
	}

	return nil
}

const (
	configLocationDiagnosticLimit = 50
	configLocationLookupBatchSize = 1000
)

func saveConfigLocations(ctx api.ScrapeContext, locations []dutyModels.ConfigLocation) ([]dutyModels.ConfigLocation, error) {
	if len(locations) == 0 {
		return nil, nil
	}

	uniqueLocations := lo.Uniq(locations)
	configIDs := lo.Uniq(lo.Map(uniqueLocations, func(location dutyModels.ConfigLocation, _ int) uuid.UUID {
		return location.ID
	}))
	var existingIDs []uuid.UUID
	for _, batch := range lo.Chunk(configIDs, configLocationLookupBatchSize) {
		var batchIDs []uuid.UUID
		if err := ctx.DB().Table("config_items").Where("id IN ?", batch).Pluck("id", &batchIDs).Error; err != nil {
			return nil, dutydb.ErrorDetails(err)
		}
		existingIDs = append(existingIDs, batchIDs...)
	}

	existing := lo.SliceToMap(existingIDs, func(id uuid.UUID) (uuid.UUID, struct{}) {
		return id, struct{}{}
	})
	valid, missing := lo.FilterReject(uniqueLocations, func(location dutyModels.ConfigLocation, _ int) bool {
		_, found := existing[location.ID]
		return found
	})

	if len(valid) == 0 {
		return missing, nil
	}

	// Use a savepoint so an insert error does not abort a transaction supplied
	// by the caller. Missing config items are filtered above because locations
	// are derived metadata and must not prevent the configs themselves saving.
	if err := ctx.DB().Transaction(func(tx *gorm.DB) error {
		return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}, {Name: "location"}}, DoNothing: true}).
			CreateInBatches(&valid, 200).Error
	}); err != nil {
		return missing, dutydb.ErrorDetails(err)
	}

	return missing, nil
}

func saveResults(ctx api.ScrapeContext, results []v1.ScrapeResult) (v1.ScrapeSummary, error) {
	var summary = v1.NewScrapeSummary()

	if len(results) == 0 {
		runAnalysisRetentionPass(ctx)
		return summary, nil
	}

	// What partial results leave out may not have been read. So they only add to the
	// relationships, access and memberships there are, as an incremental scrape does.
	if slices.ContainsFunc(results, func(r v1.ScrapeResult) bool { return r.Partial }) {
		ctx = ctx.AsIncrementalScrape()
	}

	scraperID := ctx.ScrapeConfig().GetPersistedID()

	extractResult, err := extractConfigsAndChangesFromResults(ctx, results)
	if err != nil {
		return summary, ctx.Oops().Wrapf(err, "failed to extract configs & changes from results")
	}
	summary.OrphanedChanges = append(summary.OrphanedChanges, extractResult.orphanedChanges...)
	summary.FKErrorChanges = append(summary.FKErrorChanges, extractResult.fkErrorChanges...)
	for _, w := range extractResult.warnings {
		summary.AddScrapeWarning(w)
	}
	for configType, cs := range extractResult.changeSummary {
		summary.AddChangeSummary(configType, cs)
	}

	// NOTE: On duplicate primary key do nothing
	// because an incremental scraper might have already inserted the config item.
	if err := ctx.DB().
		Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoNothing: true}).
		CreateInBatches(extractResult.newConfigs, configItemsBulkInsertSize).Error; err != nil {
		return summary, ctx.Oops().Wrapf(dutydb.ErrorDetails(err), "failed to create config items")
	}
	for _, config := range extractResult.newConfigs {
		summary.AddInserted(config.Type)
		ctx.TempCache().Insert(*config)
	}

	missingLocations, err := saveConfigLocations(ctx, extractResult.locations)
	if err != nil {
		return summary, ctx.Oops().Wrapf(err, "failed to save config locations")
	}
	if len(missingLocations) > 0 {
		for _, id := range lo.Uniq(lo.Map(missingLocations, func(location dutyModels.ConfigLocation, _ int) uuid.UUID {
			return location.ID
		})) {
			ctx.TempCache().Delete(id.String())
		}

		displayed := missingLocations
		if len(displayed) > configLocationDiagnosticLimit {
			displayed = displayed[:configLocationDiagnosticLimit]
		}
		summary.AddScrapeWarning(v1.Warning{
			Error:  "skipping config location because its config item does not exist",
			Output: displayed,
			Count:  len(missingLocations),
		})
		if rows, marshalErr := json.Marshal(displayed); marshalErr == nil {
			ctx.Logger.Warnf("skipped %d config location row(s) referencing missing config_items: rows=%s displayed=%d", len(missingLocations), rows, len(displayed))
		} else {
			ctx.Logger.Warnf("skipped %d config location row(s) referencing missing config_items", len(missingLocations))
		}
	}

	entityResult, synced, err := syncExternalEntities(ctx, extractResult, scraperID)
	if err != nil {
		summary.AddWarning("ExternalEntities", fmt.Sprintf("failed to sync external entities: %v", err))
	} else {
		summary.ExternalUsers = entityResult.Users
		summary.ExternalGroups = entityResult.Groups
		summary.ExternalRoles = entityResult.Roles
		for _, warning := range entityResult.Warnings {
			summary.AddScrapeWarning(warning)
		}
	}

	// Remap stale ExternalUserIDs after entity sync has resolved canonical IDs
	for i := range extractResult.configAccesses {
		if extractResult.configAccesses[i].ExternalUserID != nil {
			if remapped, ok := synced.UserIDMap[*extractResult.configAccesses[i].ExternalUserID]; ok {
				extractResult.configAccesses[i].ExternalUserID = &remapped
			}
		}
		if extractResult.configAccesses[i].ExternalGroupID != nil {
			if remapped, ok := synced.GroupIDMap[*extractResult.configAccesses[i].ExternalGroupID]; ok {
				extractResult.configAccesses[i].ExternalGroupID = &remapped
			}
		}
	}
	for i := range extractResult.configAccessLogs {
		if extractResult.configAccessLogs[i].ExternalUserID != uuid.Nil {
			if remapped, ok := synced.UserIDMap[extractResult.configAccessLogs[i].ExternalUserID]; ok {
				extractResult.configAccessLogs[i].ExternalUserID = remapped
			}
		}
	}

	summary.ConfigAccess.Scraped = len(extractResult.configAccesses)
	var resolvedAccesses []v1.ExternalConfigAccess
	for i := range extractResult.configAccesses {
		configAccess := &extractResult.configAccesses[i]
		if configAccess.ExternalUserID == nil && len(configAccess.ExternalUserAliases) > 0 {
			id, err := findExternalEntityIDByAliases[dutyModels.ExternalUser](ctx, configAccess.ExternalUserAliases)
			if err != nil {
				summary.AddWarning("ConfigAccess", fmt.Sprintf("failed to find user for config access (aliases=%v): %v", configAccess.ExternalUserAliases, err))
				summary.ConfigAccess.Skipped++
				continue
			}
			configAccess.ExternalUserID = id
		}

		if configAccess.ExternalRoleID == nil && len(configAccess.ExternalRoleAliases) > 0 {
			id, err := findExternalEntityIDByAliases[dutyModels.ExternalRole](ctx, configAccess.ExternalRoleAliases)
			if err != nil {
				summary.AddWarning("ConfigAccess", fmt.Sprintf("failed to find role for config access (aliases=%v): %v", configAccess.ExternalRoleAliases, err))
				summary.ConfigAccess.Skipped++
				continue
			}
			configAccess.ExternalRoleID = id
		}

		if configAccess.ExternalGroupID == nil && len(configAccess.ExternalGroupAliases) > 0 {
			id, err := findExternalEntityIDByAliases[dutyModels.ExternalGroup](ctx, configAccess.ExternalGroupAliases)
			if err != nil {
				summary.AddWarning("ConfigAccess", fmt.Sprintf("failed to find group for config access (aliases=%v): %v", configAccess.ExternalGroupAliases, err))
				summary.ConfigAccess.Skipped++
				continue
			}
			configAccess.ExternalGroupID = id
		}

		// A valid config_access requires a principal (user or group) and a role
		if configAccess.ExternalUserID == nil && configAccess.ExternalGroupID == nil {
			summary.ConfigAccess.Skipped++
			continue
		}

		if configAccess.ExternalRoleID == nil && len(configAccess.ExternalRoleAliases) == 0 {
			ctx.Logger.Warnf("skipping config access: missing role (config=%s user=%v group=%v)",
				configAccess.ConfigExternalID.Pretty().ANSI(),
				configAccess.ExternalUserAliases, configAccess.ExternalGroupAliases)
			summary.ConfigAccess.Skipped++
			continue
		}
		if configAccess.ExternalRoleID == nil {
			ctx.Logger.Warnf("skipping config access: role not found (aliases=%v config=%s)",
				configAccess.ExternalRoleAliases, configAccess.ConfigExternalID.Pretty().ANSI())
			summary.ConfigAccess.Skipped++
			continue
		}

		if configAccess.ConfigID == uuid.Nil && configAccess.ConfigExternalID.ExternalID != "" {
			lookup := configAccess.ConfigExternalID
			if lookup.ScraperID == "" && configAccess.ScraperID != "" {
				lookup.ScraperID = configAccess.ScraperID
			}
			config, err := ctx.TempCache().FindExternalID(ctx, lookup)
			if err != nil {
				summary.AddWarning("ConfigAccess", fmt.Sprintf("failed to find config (%s) for config access : %v", lookup.Pretty().ANSI(), err))
				summary.ConfigAccess.Skipped++
				continue
			} else if config == "" {
				// Certain kubernetes items are excluded, and sometimes accesses are for multiple configurations
				// where certain entities might not exist
				if ctx.ScrapeConfig().Type() != "kubernetes" {
					errMsg := fmt.Sprintf("config access references unknown config %s", lookup.Pretty().ANSI())
					if lookup.ScraperID != "all" {
						errMsg += " (set scraper_id: \"all\" on the access entry to resolve configs owned by other scrapers)"
					}

					summary.AddScrapeWarning(v1.Warning{
						Error:  errMsg,
						Input:  extractResult.transformInput,
						Expr:   extractResult.transformExpr,
						Result: configAccess,
					})
				}
				summary.ConfigAccess.Skipped++
				continue
			}

			configAccess.ConfigID = uuid.MustParse(config)
		}

		configAccess.OwnerScraperID = lo.Ternary(configAccess.OwnerScraperID == nil, scraperID, configAccess.OwnerScraperID)

		if configAccess.OwnerScraperID == nil && configAccess.ApplicationID == nil && configAccess.Source == nil {
			ctx.Logger.V(4).Infof("skipping config access row with no origin (config_id=%s)", configAccess.ConfigID)
			summary.ConfigAccess.Skipped++
			continue
		}

		resolvedAccesses = append(resolvedAccesses, *configAccess)
	}

	if len(resolvedAccesses) > 0 {
		permResult, err := upsertConfigAccess(ctx, resolvedAccesses, scraperID)
		if err != nil {
			summary.AddWarning("ConfigAccess", fmt.Sprintf("failed to upsert config access: %v", err))
		} else {
			summary.ConfigAccess.Saved += permResult.saved
			summary.ConfigAccess.ForeignKeyErrors += permResult.foreignKeyErrors
			extractResult.newChanges = append(extractResult.newChanges, permResult.added...)
			extractResult.newChanges = append(extractResult.newChanges, permResult.removed...)
			summary.ConfigAccess.Deleted += len(permResult.removed)
		}
	}

	if err := saveExternalCosts(ctx, extractResult.externalCosts, scraperID, &summary); err != nil {
		// Costs are an independent accounting stream. Surface a scrape-level error and
		// skip this cost batch, but do not prevent catalog, changes, access, or analysis
		// from completing.
		message := fmt.Sprintf("failed to save some external costs: %v", err)
		summary.AddScrapeWarning(v1.Warning{Error: message})
		ctx.JobHistory().AddError(message)
	}

	summary.AccessLogs.Scraped = len(extractResult.configAccessLogs)
	var resolvedAccessLogs []dutyModels.ConfigAccessLog
	resolvedConfigTypes := make(map[uuid.UUID]string) // ConfigID → ConfigType for resolved logs
	for _, accessLog := range extractResult.configAccessLogs {
		if accessLog.ConfigID == uuid.Nil && accessLog.ConfigExternalID.ExternalID != "" {
			config, err := ctx.TempCache().FindExternalID(ctx, accessLog.ConfigExternalID)
			if err != nil {
				summary.AddWarning("AccessLogs", fmt.Sprintf("failed to find config for access log (type=%s external_id=%s): %v", accessLog.ConfigExternalID.ConfigType, accessLog.ConfigExternalID.ExternalID, err))
				summary.AccessLogs.Skipped++
				continue
			} else if config == "" {
				errMsg := fmt.Sprintf("access log references unknown config %s", accessLog.ConfigExternalID.Key())
				if accessLog.ConfigExternalID.ScraperID != "all" {
					errMsg += " (set external_config_id.scraper_id: \"all\" to resolve configs owned by other scrapers)"
				}
				summary.AddScrapeWarning(v1.Warning{
					Error:  errMsg,
					Input:  extractResult.transformInput,
					Expr:   extractResult.transformExpr,
					Result: accessLog,
				})
				summary.AccessLogs.Skipped++
				continue
			}

			accessLog.ConfigID = uuid.MustParse(config)
		}

		if accessLog.ExternalUserID == uuid.Nil && len(accessLog.ExternalUserAliases) > 0 {
			id, err := findExternalEntityIDByAliases[dutyModels.ExternalUser](ctx, accessLog.ExternalUserAliases)
			if err != nil {
				summary.AddWarning("AccessLogs", fmt.Sprintf("failed to find user for access log (aliases=%v): %v", accessLog.ExternalUserAliases, err))
				summary.AccessLogs.Skipped++
				continue
			}
			if id != nil {
				accessLog.ExternalUserID = *id
			} else {
				if err := ensureExternalUserFromAliases(ctx, accessLog.ExternalUserAliases, scraperID); err != nil {
					ctx.Logger.Warnf("failed to auto-create external user from aliases %v: %v", accessLog.ExternalUserAliases, err)
				} else {
					id, _ = findExternalEntityIDByAliases[dutyModels.ExternalUser](ctx, accessLog.ExternalUserAliases)
					if id != nil {
						accessLog.ExternalUserID = *id
					}
				}
			}
		}

		if accessLog.ExternalUserID != uuid.Nil {
			id, err := findExternalEntityByID[dutyModels.ExternalUser](ctx, accessLog.ExternalUserID)
			if err != nil {
				summary.AddWarning("AccessLog", fmt.Sprintf("failed to look up access log user_id=%s: %v", accessLog.ExternalUserID, err))
				summary.AccessLogs.Skipped++
				continue
			}
			if id == nil {
				summary.AddWarning("AccessLog", fmt.Sprintf("access log user_id=%s aliases=%v not found, skipping", accessLog.ExternalUserID, accessLog.ExternalUserAliases))
				summary.AccessLogs.Skipped++
				continue
			}
			accessLog.ExternalUserID = *id
		}

		if accessLog.ExternalUserID == uuid.Nil {
			summary.AddWarning("AccessLog", fmt.Sprintf("access log has no user_id aliases=%v %s", accessLog.ExternalUserAliases, accessLog))
			continue
		}

		resolvedAccessLogs = append(resolvedAccessLogs, accessLog.ConfigAccessLog)
		if ct := accessLog.ConfigExternalID.ConfigType; ct != "" {
			resolvedConfigTypes[accessLog.ConfigID] = ct
		}
	}

	// Track max created_at per config type from validated access logs only,
	// so the cursor doesn't advance past rows that failed validation.
	accessLogMaxTime := map[string]time.Time{}
	for _, al := range resolvedAccessLogs {
		configType := resolvedConfigTypes[al.ConfigID]
		if configType == "" || al.CreatedAt.IsZero() {
			continue
		}
		if existing, ok := accessLogMaxTime[configType]; !ok || al.CreatedAt.After(existing) {
			accessLogMaxTime[configType] = al.CreatedAt
		}
	}
	for configType, maxTime := range accessLogMaxTime {
		if summary.ConfigTypes == nil {
			summary.ConfigTypes = make(map[string]v1.ConfigTypeScrapeSummary)
		}
		v := summary.ConfigTypes[configType]
		t := maxTime
		v.AccessLogs.LastCreatedAt = &t
		summary.ConfigTypes[configType] = v
		if summary.AccessLogs.LastCreatedAt == nil || maxTime.After(*summary.AccessLogs.LastCreatedAt) {
			summary.AccessLogs.LastCreatedAt = &t
		}
	}

	// Deduplicate by (config_id, external_user_id, scraper_id) to avoid
	// "ON CONFLICT DO UPDATE cannot affect row a second time" errors.
	type accessLogKey struct {
		ConfigID       uuid.UUID
		ExternalUserID uuid.UUID
		ScraperID      uuid.UUID
	}
	dedupedLogs := make(map[accessLogKey]dutyModels.ConfigAccessLog, len(resolvedAccessLogs))
	for _, log := range resolvedAccessLogs {
		key := accessLogKey{log.ConfigID, log.ExternalUserID, log.ScraperID}
		if existing, ok := dedupedLogs[key]; !ok || log.CreatedAt.After(existing.CreatedAt) {
			dedupedLogs[key] = log
		}
	}
	resolvedAccessLogs = make([]dutyModels.ConfigAccessLog, 0, len(dedupedLogs))
	for _, log := range dedupedLogs {
		resolvedAccessLogs = append(resolvedAccessLogs, log)
	}

	if logResult, err := SaveConfigAccessLogs(ctx, resolvedAccessLogs); err != nil {
		summary.AddWarning("AccessLogs", fmt.Sprintf("failed to save access logs: %v", err))
	} else {
		summary.AccessLogs.Saved = logResult.saved
		summary.AccessLogs.ForeignKeyErrors = logResult.foreignKeyErrors
	}

	// updatedConfigIDs are configs that were not new in this scrape.
	// We keep track of them so that we can update their last scraped time.
	// For new configs, we update scrape time based on trigger
	var updatedConfigIDs []string

	// TODO: Try this in batches as well
	for _, updateArg := range extractResult.configsToUpdate {
		updated, diffChanges, err := updateCI(ctx, &summary, updateArg.Result, updateArg.New, updateArg.Existing)
		if err != nil {
			return summary, ctx.Oops().Wrapf(err, "failed to update config item (%s)", updateArg.Existing)
		}

		if updated {
			summary.AddUpdated(updateArg.Existing.Type)
			ctx.TempCache().Insert(*updateArg.New)
			if updateArg.Result.Resolved != nil {
				updateArg.Result.Resolved.Action = "updated"
			}
		} else {
			summary.AddUnchanged(updateArg.Existing.Type)
			if updateArg.Result.Resolved != nil {
				updateArg.Result.Resolved.Action = "unchanged"
			}
		}

		if len(diffChanges) != 0 {
			extractResult.newChanges = append(extractResult.newChanges, diffChanges...)
		}
		updatedConfigIDs = append(updatedConfigIDs, updateArg.Existing.ID)
	}

	if err := updateLastScrapedTime(ctx, updatedConfigIDs); err != nil {
		return summary, ctx.Oops().Wrapf(err, "failed to update last scraped time")
	}

	if ctx.ScrapeConfig().Spec.CRDSync {
		allScrapedConfigs := append(extractResult.newConfigs, lo.Map(extractResult.configsToUpdate, func(item *updateConfigArgs, _ int) *models.ConfigItem { return item.New })...)
		if err := syncCRDChanges(ctx, allScrapedConfigs); err != nil {
			return summary, ctx.Oops().Wrapf(err, "failed to sync CRD changes")
		}
	}

	dedupWindow := ctx.Properties().Duration("changes.dedup.window", time.Hour)
	var newChanges []*models.ConfigChange
	var deduped []configChangeUpdate

	if ctx.Properties().On(false, "changes.dedup.disable") {
		newChanges = extractResult.newChanges
	} else {
		newChanges, deduped = dedupChanges(dedupWindow, extractResult.newChanges)
	}

	for _, c := range newChanges {
		ctx.Counter("config_changes", "scraper_id", ctx.ScraperID(), "change_type", c.ChangeType, "config_type", c.ConfigType).Add(1)
		summary.AddChanges(c.ConfigType, 1)
	}

	for _, c := range deduped {
		ctx.Counter("config_changes_deduped", "scraper_id", ctx.ScraperID(), "change_type", c.Change.ChangeType, "config_type", c.Change.ConfigType).Add(1)
		summary.AddDeduped(c.Change.ConfigType, 1)
	}

	if err := ctx.DB().CreateInBatches(&newChanges, configItemsBulkInsertSize).Error; err != nil {
		if !dutydb.IsForeignKeyError(err) {
			return summary, ctx.Oops().Wrapf(dutydb.ErrorDetails(err), "failed to create config changes")
		}

		for _, c := range newChanges {
			if err := ctx.DB().Create(&c).Error; err != nil {
				if !dutydb.IsForeignKeyError(err) {
					return summary, ctx.Oops().With("config_id", c.ConfigID, "change_type", c.ChangeType).Wrapf(dutydb.ErrorDetails(err), "failed to create config change")
				}

				ctx.Errorf("failed to save config change: (config:%s, details:%v changeType:%s, externalChangeID:%s), err=%v", c.ConfigID, c.Details, c.ChangeType, lo.FromPtr(c.ExternalChangeID), err)
				summary.AddChangeSummary(c.ConfigType, v1.ChangeSummary{ForeignKeyErrors: 1})
			}
		}
	}

	// Link artifacts to their config changes
	linkArtifactsToChanges(ctx, newChanges)

	for _, dedup := range deduped {
		var createdAt any = dedup.Change.CreatedAt
		if dedup.Change.CreatedAt.IsZero() {
			createdAt = duty.Now()
		}
		update := map[string]any{
			"change_type":         dedup.Change.ChangeType,
			"count":               gorm.Expr("count + ?", dedup.CountIncrement),
			"created_at":          createdAt,
			"created_by":          dedup.Change.CreatedBy,
			"details":             dedup.Change.Details,
			"diff":                dedup.Change.Diff,
			"external_change_id":  dedup.Change.ExternalChangeID,
			"external_created_by": dedup.Change.ExternalCreatedBy,
			"severity":            dedup.Change.Severity,
			"source":              dedup.Change.Source,
			"summary":             dedup.Change.Summary,
		}

		if dedup.Change.Patches != "" {
			update["patches"] = dedup.Change.Patches
		}

		if err := ctx.DB().Model(&models.ConfigChange{}).Where("id = ?", dedup.Change.ID).UpdateColumns(update).Error; err != nil {
			return summary, ctx.Oops().With("change_id", dedup.Change.ID).Wrapf(dutydb.ErrorDetails(err), "failed to create deduped config changes")
		}
	}

	// TODO: Find a way to bulk insert these changes.
	// Couldn't find a way to do it with gorm.
	// Cannot use .Save() because it will try to insert first and then update.
	// That'll trigger the .BeforeCreate() hook which doesn't have a ON Conflict clause on the primary key.
	for _, changeToUpdate := range extractResult.changesToUpdate {
		if err := ctx.DB().Updates(&changeToUpdate).Error; err != nil {
			return summary, ctx.Oops().With("change_id", changeToUpdate.ID).Wrapf(err, "failed to update config changes")
		}
	}

	var (
		relationshipToForm               []relationshipWithOrigin
		resultsWithRelationshipSelectors []v1.ScrapeResult
	)

	for i := range results {
		result := &results[i]
		if result.AnalysisResult != nil {
			if err := upsertAnalysis(ctx, result); err != nil {
				return summary, ctx.Oops().Wrapf(err, "failed to upsert analysis (%s)", result)
			}
		}

		for _, rel := range result.RelationshipResults {
			relationshipToForm = append(relationshipToForm, relationshipWithOrigin{
				Relationship: rel,
				Origin:       result,
			})
		}
		if len(result.RelationshipSelectors) != 0 {
			resultsWithRelationshipSelectors = append(resultsWithRelationshipSelectors, *result)
		}
	}

	if res, err := relationshipSelectorToResults(ctx.DutyContext(), resultsWithRelationshipSelectors); err != nil {
		return summary, ctx.Oops().Wrapf(err, "failed to get relationship results from relationship selectors")
	} else {
		for _, r := range res {
			relationshipToForm = append(relationshipToForm, relationshipWithOrigin{Relationship: r})
		}

		for i := range results {
			for _, r := range res {
				if (r.ConfigExternalID.ExternalID == results[i].ID && r.ConfigExternalID.ConfigType == results[i].Type) ||
					(r.RelatedExternalID.ExternalID == results[i].ID && r.RelatedExternalID.ConfigType == results[i].Type) {
					results[i].RelationshipResults = append(results[i].RelationshipResults, r)
				}
			}
		}
	}

	if err := relationshipResultHandler(ctx, relationshipToForm); err != nil {
		return summary, ctx.Oops().Wrapf(err, "failed to form relationships")
	}

	runAnalysisRetentionPass(ctx)

	scraperId := ctx.ScraperID()
	for kind, v := range summary.ConfigTypes {

		if v.Added > 0 {
			ctx.Counter("scraper_added", "scraper_id", scraperId, "kind", kind).Add(v.Added)
		}
		if v.Updated > 0 {
			ctx.Counter("scraper_updated", "scraper_id", scraperId, "kind", kind).Add(v.Updated)
		}

		ignored, orphaned, fk_errors := v.Change.Totals()

		if ignored > 0 {
			ctx.Counter("scraper_changes_ignored", "scraper_id", scraperId, "kind", kind).Add(ignored)
		}

		if orphaned > 0 {
			ctx.Counter("scraper_changes_orphaned", "scraper_id", scraperId, "kind", kind).Add(orphaned)
		}
		if fk_errors > 0 {
			ctx.Counter("scraper_changes_fk_errors", "scraper_id", scraperId, "kind", kind).Add(fk_errors)
		}
	}

	// Retain last_created_at from the previous scrape when no new access logs were seen for a type
	prev := ctx.LastScrapeSummary()
	for configType, prevType := range prev.ConfigTypes {
		if prevType.AccessLogs.LastCreatedAt != nil {
			if summary.ConfigTypes == nil {
				summary.ConfigTypes = make(map[string]v1.ConfigTypeScrapeSummary)
			}
			cur := summary.ConfigTypes[configType]
			if cur.AccessLogs.LastCreatedAt == nil {
				cur.AccessLogs.LastCreatedAt = prevType.AccessLogs.LastCreatedAt
			}
			summary.ConfigTypes[configType] = cur
		}
	}
	if prev.AccessLogs.LastCreatedAt != nil && summary.AccessLogs.LastCreatedAt == nil {
		summary.AccessLogs.LastCreatedAt = prev.AccessLogs.LastCreatedAt
	}

	if summary.HasUpdates() {
		ctx.Logger.Debugf("Updates %s", summary)
	} else {
		ctx.Logger.V(4).Infof("No Update: %s", summary)
	}

	return summary, nil
}

var lastScrapedTimeMutex sync.Map

func updateLastScrapedTime(ctx api.ScrapeContext, ids []string) error {
	ids = lo.Uniq(ids)
	if len(ids) == 0 {
		return nil
	}

	{
		// an incremental scraper might be trying to update last_scraped_time at the same time.
		l, _ := lastScrapedTimeMutex.LoadOrStore(ctx.ScraperID(), &sync.Mutex{})
		mu := l.(*sync.Mutex)

		mu.Lock()
		defer mu.Unlock()
	}

	batchSize := 5000
	batches := lo.Chunk(ids, batchSize)

	for _, batch := range batches {
		if err := ctx.DB().
			Model(&dutyModels.ConfigItemLastScrapedTime{}).
			Where("config_id in (?)", batch).
			Update("last_scraped_time", duty.Now()).Error; err != nil {
			return err
		}
	}

	return nil
}

// generateDiffChange calculates the diff (git style) and patches between the
// given 2 config items and returns a ChangeResult if there are any changes.
func generateDiffChange(ctx api.ScrapeContext, newConf, prev models.ConfigItem) (*v1.ChangeResult, error) {
	if changeTypExclusion, ok := lo.FromPtr(newConf.Labels)[v1.AnnotationIgnoreChangeByType]; ok {
		if collections.MatchItems(v1.ChangeTypeDiff, strings.Split(changeTypExclusion, ",")...) {
			if ctx.PropertyOn(false, "log.exclusions") {
				ctx.Logger.V(4).Infof("excluding diff change for config(%s) with annotation (%s)", newConf, changeTypExclusion)
			}
			return nil, nil
		}
	}

	var _timer *timer.MemoryTimer
	if ctx.Properties().On(false, "scraper.log.items") {
		ctx.Logger.V(5).Infof("generating diff for %s", newConf.Label())
	}
	if ctx.Logger.IsLevelEnabled(4) && len(*newConf.Config) > ctx.Properties().Int("scraper.diff.timer.minSize", 1024*20) {
		_timer = lo.ToPtr(timer.NewMemoryTimer())
	}

	start := time.Now()

	diff, err := GenerateDiff(ctx.Context, *newConf.Config, *prev.Config)
	if err != nil {
		return nil, fmt.Errorf("failed to generate diff: %w", err)
	}

	duration := time.Since(start)

	ctx.Histogram("scraper_diff_duration",
		[]float64{1, 10, 100, 1000, 10000}, "scraper", ctx.ScraperID()).
		Record(time.Duration(duration.Milliseconds()))

	msg := fmt.Sprintf("generated in %dms for %s size=%s diff=%s",
		duration.Milliseconds(),
		newConf.Label(),
		text.HumanizeBytes(len(*newConf.Config)),
		text.HumanizeBytes(len(diff)),
	)
	if _timer != nil {
		msg += " " + _timer.End()
	}

	if duration > ctx.Properties().Duration("scraper.log.slow_diff_threshold", time.Second) {
		ctx.Logger.Warnf("SLOW DIFF >= %s", msg)
	} else if ctx.Properties().On(false, "scraper.log.items") {
		ctx.Logger.V(4).Infof("%s", msg)
	}

	if diff == "" {
		return nil, nil
	}

	patch, err := jsonpatch.CreateMergePatch([]byte(*newConf.Config), []byte(*prev.Config))
	if err != nil {
		return nil, fmt.Errorf("failed to create merge patch: %w", err)
	}

	var patchJSON map[string]any
	if err := json.Unmarshal(patch, &patchJSON); err != nil {
		return nil, fmt.Errorf("failed to unmarshal patch: %w", err)
	}

	return &v1.ChangeResult{
		ConfigType: newConf.Type,
		ChangeType: v1.ChangeTypeDiff,
		ConfigID:   newConf.ID,
		ExternalID: newConf.ExternalID[0],
		Diff:       &diff,
		Patches:    string(patch),
		Summary:    strings.Join(utils.ExtractLeafNodesAndCommonParents(patchJSON), ", "),
		Source:     v1.ChangeTypeDiff,
	}, nil
}

func relationshipSelectorToResults(ctx dutyContext.Context, inputs []v1.ScrapeResult) ([]v1.RelationshipResult, error) {
	var relationships []v1.RelationshipResult

	for _, input := range inputs {
		for _, directedRelationship := range input.RelationshipSelectors {
			linkedConfigs, err := FindConfigsByRelationshipSelector(ctx, directedRelationship.Selector)
			if err != nil {
				return nil, fmt.Errorf("failed to find config items by relationship selector: %w", err)
			}

			for _, config := range linkedConfigs {
				rel := v1.RelationshipResult{
					ConfigExternalID: v1.ExternalID{ExternalID: input.ID, ConfigType: input.Type},
					RelatedConfigID:  config.ID.String(),
					RelatedExternalID: v1.ExternalID{
						ExternalID: lo.CoalesceOrEmpty(config.ExternalID...),
						ConfigType: lo.FromPtr(config.Type),
					},
				}

				if directedRelationship.Parent {
					rel.Swap()
				}

				relationships = append(relationships, rel)
			}
		}
	}

	ctx.Logger.V(5).Infof("formed %d relationships from selectors", len(relationships))
	return relationships, nil
}

type relationshipWithOrigin struct {
	Relationship v1.RelationshipResult
	Origin       *v1.ScrapeResult
}

func relationshipResultHandler(ctx api.ScrapeContext, relationships []relationshipWithOrigin) error {
	ctx.Logger.V(5).Infof("saving %d relationships", len(relationships))
	logMissing := ctx.PropertyOn(false, "log.missing")
	logRelationships := ctx.PropertyOn(false, "log.relationships")

	var matched, unmatched int
	var configItemRelationships []models.ConfigRelationship
	for _, rel := range relationships {
		relationship := rel.Relationship

		var configID, configName string
		if relationship.ConfigID != "" {
			configItem, err := ctx.TempCache().Get(ctx, relationship.ConfigID)
			if err != nil {
				ctx.Errorf("error fetching external config item(id=%s): %v", relationship.ConfigID, err)
				continue
			}
			if configItem == nil {
				unmatched++
				if logRelationships {
					ctx.Logger.Infof("relationship: config %s not found", relationship.ConfigID)
				} else if logMissing {
					ctx.Logger.Tracef("config item: %s not found in db for relation", relationship.RelatedConfigID)
				}
				appendResolvedRelationship(rel.Origin, relationship, "", "", false)
				continue
			}
			configID = configItem.ID
			configName = lo.FromPtr(configItem.Name)
		} else {
			configItem, err := ctx.TempCache().Find(ctx, relationship.ConfigExternalID)
			if err != nil {
				ctx.Errorf("error fetching config item(id=%s): %v", relationship.ConfigExternalID, err)
				continue
			}
			if configItem == nil {
				unmatched++
				if logRelationships {
					ctx.Logger.Infof("relationship: config %s not found (related=%s)", relationship.ConfigExternalID, cUtils.Coalesce(relationship.RelatedConfigID, relationship.RelatedExternalID.String()))
				} else if logMissing {
					ctx.Logger.Tracef("%s: parent config (%s) not found", relationship.ConfigExternalID, cUtils.Coalesce(relationship.RelatedConfigID, relationship.RelatedExternalID.String()))
				}
				appendResolvedRelationship(rel.Origin, relationship, "", "", false)
				continue
			}
			configID = configItem.ID
			configName = lo.FromPtr(configItem.Name)
		}

		var relatedID, relatedName string
		if relationship.RelatedConfigID != "" {
			relatedCI, err := ctx.TempCache().Get(ctx, relationship.RelatedConfigID)
			if err != nil {
				ctx.Errorf("error fetching related config item(id=%s): %v", relationship.RelatedConfigID, err)
				continue
			}
			if relatedCI == nil {
				unmatched++
				if logRelationships {
					ctx.Logger.Infof("relationship: related config %s not found (config=%s)", relationship.RelatedConfigID, configID)
				} else if logMissing {
					ctx.Logger.Tracef("related config item: %s not found in db for relation", relationship.RelatedConfigID)
				}
				appendResolvedRelationship(rel.Origin, relationship, configName, "", false)
				continue
			}
			relatedID = relatedCI.ID
			relatedName = lo.FromPtr(relatedCI.Name)
		} else {
			relatedCI, err := ctx.TempCache().Find(ctx, relationship.RelatedExternalID)
			if err != nil {
				ctx.Errorf("error fetching external config item(id=%s): %v", relationship.RelatedExternalID, err)
				continue
			}
			if relatedCI == nil {
				unmatched++
				if logRelationships {
					ctx.Logger.Infof("relationship: related config %s not found (config=%s)", relationship.RelatedExternalID, configID)
				} else if logMissing {
					ctx.Logger.Tracef("%s: related config (%s) not found", configID, relationship.RelatedExternalID)
				}
				appendResolvedRelationship(rel.Origin, relationship, configName, "", false)
				continue
			}
			relatedID = relatedCI.ID
			relatedName = lo.FromPtr(relatedCI.Name)
		}

		if relatedID == "" || configID == "" {
			unmatched++
			appendResolvedRelationship(rel.Origin, relationship, configName, relatedName, false)
			continue
		}

		matched++
		appendResolvedRelationship(rel.Origin, relationship, configName, relatedName, true)
		configItemRelationships = append(configItemRelationships, models.ConfigRelationship{
			ConfigID:  configID,
			RelatedID: relatedID,
			Relation:  relationship.Relationship,
			ScraperID: ctx.ScraperIDUUID(),
		})
	}

	if logRelationships {
		ctx.Logger.Infof("relationships: %d matched, %d unmatched (of %d total)", matched, unmatched, len(relationships))
	}

	return UpdateConfigRelatonships(ctx, configItemRelationships)
}

func appendResolvedRelationship(origin *v1.ScrapeResult, rel v1.RelationshipResult, configName, relatedName string, matched bool) {
	if origin == nil || origin.Resolved == nil {
		return
	}
	origin.Resolved.Relationships = append(origin.Resolved.Relationships, v1.ResolvedRelationshipRef{
		Query:       rel,
		ConfigName:  configName,
		RelatedName: relatedName,
		Matched:     matched,
	})
}

type updateConfigArgs struct {
	Result   *v1.ScrapeResult
	Existing *models.ConfigItem
	New      *models.ConfigItem
}

type configExternalKey struct {
	externalID string
	parentType string
}

type accessLogUpsertResult struct {
	saved            int
	foreignKeyErrors int
}

// SaveConfigAccessLogs upserts access-log rows into config_access_logs with
// FK-violation recovery. Matches the pattern in upsertConfigAccess: temp
// table, stub-user backfill for missing external_user_id FKs, bulk upsert
// inside a savepoint, and a row-by-row fallback that isolates rows whose
// FK still can't be satisfied. Rows that remain unresolvable are counted
// in result.foreignKeyErrors and diagnostics are logged via
// logAccessLogFKDiagnostics.
//
// All input rows are expected to belong to the current scraper. Any row
// with a mismatched ScraperID is dropped with a warning (single
// enforcement point for scraper isolation — subsequent SQL trusts it).
func SaveConfigAccessLogs(ctx api.ScrapeContext, accessLogs []dutyModels.ConfigAccessLog) (accessLogUpsertResult, error) {
	var result accessLogUpsertResult
	if len(accessLogs) == 0 {
		return result, nil
	}

	var scraperIDPtr *uuid.UUID
	if sc := ctx.ScrapeConfig(); sc != nil {
		scraperIDPtr = sc.GetPersistedID()
	}
	if scraperIDPtr == nil || *scraperIDPtr == uuid.Nil {
		// No persisted scraper id ⇒ no stub-user path (stubs need a
		// scraper_id on their rows). Fall back to the simple single-
		// statement upsert and surface any error directly.
		if err := ctx.DB().Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "config_id"}, {Name: "external_user_id"}, {Name: "scraper_id"}},
			DoUpdates: clause.Set{
				{Column: clause.Column{Name: "created_at"}, Value: gorm.Expr("excluded.created_at")},
				{Column: clause.Column{Name: "mfa"}, Value: gorm.Expr("excluded.mfa")},
				{Column: clause.Column{Name: "properties"}, Value: gorm.Expr("excluded.properties")},
				{Column: clause.Column{Name: "count"}, Value: gorm.Expr(`config_access_logs."count" + 1`)},
			},
			Where: clause.Where{Exprs: []clause.Expression{
				clause.Expr{SQL: "excluded.created_at > config_access_logs.created_at"},
			}},
		}).CreateInBatches(&accessLogs, configItemsBulkInsertSize).Error; err != nil {
			return result, err
		}
		result.saved = len(accessLogs)
		return result, nil
	}
	scraperID := *scraperIDPtr

	// Pre-filter to the current scraper. Any mismatched row would indicate
	// an upstream bug; drop and warn so it surfaces.
	filtered := accessLogs[:0:0]
	var dropped int
	for _, log := range accessLogs {
		if log.ScraperID != scraperID {
			dropped++
			continue
		}
		filtered = append(filtered, log)
	}
	if dropped > 0 {
		ctx.Logger.Warnf("SaveConfigAccessLogs: dropped %d access-log row(s) whose scraper_id did not match the current scraper %s", dropped, scraperID)
	}
	if len(filtered) == 0 {
		return result, nil
	}
	result.saved = len(filtered)

	now := time.Now()
	scraperIDStr := scraperID.String()
	tempTable := fmt.Sprintf("_scrape_config_access_logs_%s", sanitizeForTempTable(scraperIDStr))

	tx := ctx.DB().Begin()
	if tx.Error != nil {
		return result, fmt.Errorf("failed to begin transaction: %w", tx.Error)
	}
	defer func() {
		if r := recover(); r != nil {
			tx.Rollback()
			panic(r)
		}
	}()

	if err := duty.ApplySessionProperties(ctx.DutyContext(), tx); err != nil {
		tx.Rollback()
		return result, fmt.Errorf("failed to apply session properties: %w", err)
	}

	if err := createTempAndInsert(tx, tempTable, "config_access_logs", filtered); err != nil {
		tx.Rollback()
		return result, fmt.Errorf("failed to setup temp access logs: %w", err)
	}

	// Stub external_users for any missing user references so the
	// config_access_logs FK insert doesn't fail. Savepoint-guarded so a
	// stub insert error doesn't abort the outer tx. Mirrors the user
	// branch in upsertConfigAccess.
	stubSQL := fmt.Sprintf(`
		INSERT INTO external_users (id, name, aliases, scraper_id, created_at, updated_at, account_id, user_type)
		SELECT DISTINCT t.external_user_id, t.external_user_id::text, NULL::text[], ?::uuid, ?::timestamptz, ?::timestamptz, '', 'Stub'
		FROM %s t
		WHERE t.external_user_id IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM external_users e WHERE e.id = t.external_user_id)
		ON CONFLICT DO NOTHING
	`, tempTable)
	if err := tx.Exec("SAVEPOINT stub_user_access_logs").Error; err != nil {
		ctx.Logger.Warnf("failed to create savepoint for access-log stub users: %v", err)
	} else {
		r := tx.Exec(stubSQL, scraperIDStr, now, now)
		if r.Error != nil {
			ctx.Logger.Warnf("failed to create stub users for access logs: %v", r.Error)
			tx.Exec("ROLLBACK TO SAVEPOINT stub_user_access_logs")
		} else {
			tx.Exec("RELEASE SAVEPOINT stub_user_access_logs")
			if r.RowsAffected > 0 {
				ctx.Logger.Warnf("created %d stub user(s) for missing access_log references", r.RowsAffected)
			}
		}
	}

	// Bulk upsert from temp to live. Wrapped in a savepoint so an FK
	// violation can be caught and recovered with a row-by-row retry.
	bulkSQL := fmt.Sprintf(`
		INSERT INTO config_access_logs (config_id, external_user_id, scraper_id, created_at, mfa, properties, count)
		SELECT config_id, external_user_id, scraper_id, created_at, mfa, properties, COALESCE(count, 1)
		FROM %s
		ON CONFLICT (config_id, external_user_id, scraper_id) DO UPDATE SET
			created_at = excluded.created_at,
			mfa = excluded.mfa,
			properties = excluded.properties,
			count = config_access_logs."count" + 1
		WHERE excluded.created_at > config_access_logs.created_at
	`, tempTable)

	tx.Exec("SAVEPOINT bulk_insert_access_logs")
	if err := tx.Exec(bulkSQL).Error; err != nil {
		if !dutydb.IsForeignKeyError(err) {
			tx.Rollback()
			return result, fmt.Errorf("failed to upsert config access logs: %w", err)
		}

		// Recover the tx from the aborted bulk insert; temp table is
		// preserved across savepoint rollback.
		tx.Exec("ROLLBACK TO SAVEPOINT bulk_insert_access_logs")

		// Row-by-row fallback with per-row exception handling. Rows that
		// succeed are deleted from the temp table; rows that still trip
		// the FK remain and are counted below.
		fallbackSQL := fmt.Sprintf(`
			DO $$
			DECLARE
				v_rec RECORD;
			BEGIN
				FOR v_rec IN SELECT * FROM %s LOOP
					BEGIN
						INSERT INTO config_access_logs (config_id, external_user_id, scraper_id, created_at, mfa, properties, count)
						VALUES (v_rec.config_id, v_rec.external_user_id, v_rec.scraper_id, v_rec.created_at, v_rec.mfa, v_rec.properties, COALESCE(v_rec.count, 1))
						ON CONFLICT (config_id, external_user_id, scraper_id) DO UPDATE SET
							created_at = excluded.created_at,
							mfa = excluded.mfa,
							properties = excluded.properties,
							count = config_access_logs."count" + 1
						WHERE excluded.created_at > config_access_logs.created_at;
						DELETE FROM %s
						WHERE config_id = v_rec.config_id
							AND external_user_id = v_rec.external_user_id
							AND scraper_id = v_rec.scraper_id;
					EXCEPTION WHEN foreign_key_violation THEN
						NULL;
					END;
				END LOOP;
			END $$;
		`, tempTable, tempTable)

		if err := tx.Exec(fallbackSQL).Error; err != nil {
			tx.Rollback()
			return result, fmt.Errorf("failed to fallback upsert config access logs: %w", err)
		}

		var fkErrorCount int64
		tx.Raw(fmt.Sprintf("SELECT count(*) FROM %s", tempTable)).Scan(&fkErrorCount)
		result.foreignKeyErrors = int(fkErrorCount)
		result.saved -= result.foreignKeyErrors

		if fkErrorCount > 0 {
			ctx.Logger.Warnf("config_access_logs: %d rows with FK violations (scraper=%s)", fkErrorCount, scraperIDStr)
			logAccessLogFKDiagnostics(ctx, tx, tempTable)
		}
	}

	if err := tx.Commit().Error; err != nil {
		return result, fmt.Errorf("failed to commit config access logs transaction: %w", err)
	}

	return result, nil
}

// logAccessLogFKDiagnostics mirrors logFKDiagnostics (permission_changes.go)
// but scoped to config_access_logs: only external_user_id and config_id are
// relevant (access logs don't reference roles or groups). Classifies the
// remaining unresolvable rows and logs a grouped breakdown.
func logAccessLogFKDiagnostics(ctx api.ScrapeContext, tx *gorm.DB, tempTable string) {
	type diagRow struct {
		ExternalUserID *uuid.UUID `gorm:"column:external_user_id"`
		ConfigID       *uuid.UUID `gorm:"column:config_id"`
		Reason         string     `gorm:"column:reason"`
	}

	diagSQL := fmt.Sprintf(`
		SELECT t.external_user_id, t.config_id,
			CASE
				WHEN t.external_user_id IS NOT NULL AND eu.id IS NULL THEN 'user_missing'
				WHEN t.external_user_id IS NOT NULL AND eu.deleted_at IS NOT NULL THEN 'user_deleted'
				WHEN NOT EXISTS (SELECT 1 FROM config_items ci WHERE ci.id = t.config_id) THEN 'config_missing'
				ELSE 'unknown'
			END AS reason
		FROM %s t
		LEFT JOIN external_users eu ON eu.id = t.external_user_id
		LIMIT 100
	`, tempTable)

	var rows []diagRow
	if err := tx.Raw(diagSQL).Scan(&rows).Error; err != nil {
		ctx.Logger.Warnf("  failed to diagnose access-log FK errors: %v", err)
		return
	}

	type groupKey struct {
		Reason string
		FKID   string
	}
	counts := make(map[groupKey]int)
	for _, row := range rows {
		fkID := "unknown"
		switch row.Reason {
		case "user_missing", "user_deleted":
			fkID = uuidPtrStr(row.ExternalUserID)
		case "config_missing":
			fkID = uuidPtrStr(row.ConfigID)
		}
		counts[groupKey{Reason: row.Reason, FKID: fkID}]++
	}

	logged := 0
	for key, count := range counts {
		if logged >= 10 {
			break
		}
		ctx.Logger.Warnf("  reason=%s id=%s count=%d", key.Reason, key.FKID, count)
		logged++
	}
}

// extractResult holds the extracted configs & changes from the scrape result
type extractResult struct {
	newConfigs      []*models.ConfigItem
	configsToUpdate []*updateConfigArgs
	newChanges      []*models.ConfigChange
	changesToUpdate []*models.ConfigChange
	locations       []dutyModels.ConfigLocation

	externalUsers      []dutyModels.ExternalUser
	externalGroups     []dutyModels.ExternalGroup
	externalUserGroups []v1.ExternalUserGroup

	externalRoles    []dutyModels.ExternalRole
	configAccesses   []v1.ExternalConfigAccess
	configAccessLogs []v1.ExternalConfigAccessLog
	externalCosts    []v1.ExternalCost

	changeSummary   v1.ChangeSummaryByType
	orphanedChanges []v1.ChangeResult
	fkErrorChanges  []v1.ChangeResult
	warnings        []v1.Warning

	transformInput any
	transformExpr  string
}

func NewExtractResult() *extractResult {
	return &extractResult{
		changeSummary: make(v1.ChangeSummaryByType),
	}
}

func extractConfigsAndChangesFromResults(ctx api.ScrapeContext, results []v1.ScrapeResult) (*extractResult, error) {
	var (
		extractResult         = NewExtractResult()
		allConfigs            = make([]*models.ConfigItem, 0, len(results))
		parentTypeToConfigMap = make(map[configExternalKey]string)
	)

	for i := range results {
		result := &results[i]
		result.Resolved = &v1.ScrapeResultResolved{}

		var ci *models.ConfigItem
		var err error

		if len(result.ExternalUsers) > 0 {
			extractResult.externalUsers = append(extractResult.externalUsers, result.ExternalUsers...)
		}

		if len(result.ExternalGroups) > 0 {
			extractResult.externalGroups = append(extractResult.externalGroups, result.ExternalGroups...)
		}

		if len(result.ExternalRoles) > 0 {
			extractResult.externalRoles = append(extractResult.externalRoles, result.ExternalRoles...)
		}

		if len(result.ConfigAccess) > 0 {
			extractResult.configAccesses = append(extractResult.configAccesses, result.ConfigAccess...)
		}

		if len(result.ConfigAccessLogs) > 0 {
			extractResult.configAccessLogs = append(extractResult.configAccessLogs, lo.Map(result.ConfigAccessLogs, func(accessLog v1.ExternalConfigAccessLog, _ int) v1.ExternalConfigAccessLog {
				accessLog.ScraperID = lo.FromPtr(ctx.ScrapeConfig().GetPersistedID())
				return accessLog
			})...)
		}

		if len(result.ExternalUserGroups) > 0 {
			extractResult.externalUserGroups = append(extractResult.externalUserGroups, result.ExternalUserGroups...)
		}

		if len(result.ExternalCosts) > 0 {
			extractResult.externalCosts = append(extractResult.externalCosts, result.ExternalCosts...)
		}

		if len(result.Warnings) > 0 {
			extractResult.warnings = append(extractResult.warnings, result.Warnings...)
		}

		if result.TransformInput != nil && extractResult.transformInput == nil {
			extractResult.transformInput = result.TransformInput
			extractResult.transformExpr = result.TransformExpr
		}

		if result.Name == "" {
			result.Name = lo.CoalesceOrEmpty(lo.FirstOrEmpty(result.Aliases), result.ID)
		}

		if result.ID != "" {
			ci, err = NewConfigItemFromResult(ctx, *result)
			if err != nil {
				return nil, fmt.Errorf("unable to create config item(%s): %w", result, err)
			}

			if len(ci.ExternalID) == 0 {
				return nil, fmt.Errorf("config item %s has no external id", ci)
			}

			existing, err := ctx.TempCache().Get(ctx, ci.ID)
			if err != nil {
				return nil, fmt.Errorf("unable to lookup existing config(%s): %w", ci, err)
			}

			// The primary external ID can change while a stable alias continues to
			// identify the same config. An explicit ConfigID is authoritative, so
			// never replace it with a config matched by an alias.
			if result.ConfigID == nil && (existing == nil || existing.ID == "") {
				for _, extID := range ci.ExternalID {
					ext := v1.ExternalID{ConfigType: ci.Type, ExternalID: extID}
					if c, err := ctx.TempCache().Find(ctx, ext); err != nil {
						return nil, fmt.Errorf("unable to lookup external id(%s): %w", ext, err)
					} else if c != nil && c.ID != "" {
						existing = c
						ci.ID = c.ID
						break
					}
				}
			}

			for _, extID := range ci.ExternalID {
				parentTypeToConfigMap[configExternalKey{externalID: extID, parentType: ci.Type}] = ci.ID
			}

			allConfigs = append(allConfigs, ci)
			if result.Config != nil {
				if existing == nil || existing.ID == "" {
					result.Resolved.Action = "inserted"
					extractResult.newConfigs = append(extractResult.newConfigs, ci)
				} else {
					ci.ParentID = existing.ParentID
					ci.Path = existing.Path

					extractResult.configsToUpdate = append(extractResult.configsToUpdate, &updateConfigArgs{
						Result:   result,
						Existing: existing,
						New:      ci,
					})
				}
			}

			if result.Config == nil && (existing == nil || existing.ID == "") && len(result.Locations) > 0 {
				extractResult.warnings = append(extractResult.warnings, v1.Warning{
					Error:  fmt.Sprintf("skipping locations for unknown config type=%s external_id=%s", result.Type, result.ID),
					Result: result,
				})
			} else {
				for _, l := range result.Locations {
					extractResult.locations = append(extractResult.locations, dutyModels.ConfigLocation{
						ID:       uuid.MustParse(ci.ID),
						Location: l,
					})
				}
			}

			// Metadata-only results for unknown configs are not persisted, so caching
			// them would create phantom config IDs that later rows could reference.
			if result.Config != nil {
				cacheItem := *ci
				if cacheItem.CreatedAt.IsZero() {
					if existing != nil && existing.ID != "" && !existing.CreatedAt.IsZero() {
						cacheItem.CreatedAt = existing.CreatedAt
					} else {
						cacheItem.CreatedAt = time.Now().UTC()
					}
				}

				ctx.TempCache().Insert(cacheItem)
			}
		}

		if chResult, err := extractChanges(ctx, result, ci); err != nil {
			return nil, err
		} else {
			if !chResult.changeSummary.IsEmpty() {
				var configType string
				if ci != nil {
					configType = ci.Type
				} else if len(result.Changes) > 0 {
					configType = result.Changes[0].ConfigType
				}

				if configType == "" {
					configType = "None"
				}

				extractResult.changeSummary.Merge(configType, chResult.changeSummary)
			}

			extractResult.newChanges = append(extractResult.newChanges, chResult.newChanges...)
			extractResult.changesToUpdate = append(extractResult.changesToUpdate, chResult.changesToUpdate...)
			extractResult.orphanedChanges = append(extractResult.orphanedChanges, chResult.orphanedChanges...)
		}
	}

	// Calculate the parents and children only after we have all the config items.
	// This is because, on the first run, we don't have any configs at all in the DB.
	// So, all the parent lookups will return empty result and no parent will be set.
	// This way, we can first look for the parents within the result set.
	// Build a map from config item ID to the originating ScrapeResult for resolved feedback
	resultsByConfigID := make(map[string]*v1.ScrapeResult, len(results))
	for i := range results {
		if results[i].ID != "" {
			// Key by the config item ID (which is derived from ExternalID during NewConfigItemFromResult)
			for _, ci := range allConfigs {
				if len(ci.ExternalID) > 0 && ci.ExternalID[0] == results[i].ID {
					resultsByConfigID[ci.ID] = &results[i]
					break
				}
			}
		}
	}

	if err := setConfigProbableParents(ctx, parentTypeToConfigMap, allConfigs, resultsByConfigID); err != nil {
		return nil, fmt.Errorf("unable to set parents: %w", err)
	}

	if err := setConfigPaths(ctx, allConfigs); err != nil {
		return nil, fmt.Errorf("unable to set config paths: %w", err)
	}

	// run this after setting the config path. else whatever the parent is set here will be overwritten by it.
	if err := setParentForChildren(ctx, allConfigs); err != nil {
		return nil, fmt.Errorf("unable to set children: %w", err)
	}

	if ctx.IsIncrementalScrape() {
		// This is to preserve the child-parent hard relationship
		// when the child doesn't know about its parent.
		for _, c := range allConfigs {
			if parentID, ok := ParentCache.Get(c.ID); ok {
				c.ParentID = lo.ToPtr(parentID.(string))
			}
		}
	}

	// We sort the new config items such that parents are always first.
	// This avoids foreign key constraint errors.
	slices.SortFunc(extractResult.newConfigs, func(a, b *models.ConfigItem) int {
		if len(a.Path) < len(b.Path) {
			return -1
		}

		if len(a.Path) > len(b.Path) {
			return 1
		}

		return 0
	})

	extractResult.externalUsers = dedupeByID(extractResult.externalUsers,
		func(u dutyModels.ExternalUser) uuid.UUID { return u.ID },
		func(u dutyModels.ExternalUser) []string { return u.Aliases },
		func(u *dutyModels.ExternalUser, a []string) { u.Aliases = a },
	)
	extractResult.externalGroups = dedupeByID(extractResult.externalGroups,
		func(g dutyModels.ExternalGroup) uuid.UUID { return g.ID },
		func(g dutyModels.ExternalGroup) []string { return g.Aliases },
		func(g *dutyModels.ExternalGroup, a []string) { g.Aliases = a },
	)
	extractResult.externalRoles = dedupeByID(extractResult.externalRoles,
		func(r dutyModels.ExternalRole) uuid.UUID { return r.ID },
		func(r dutyModels.ExternalRole) []string { return r.Aliases },
		func(r *dutyModels.ExternalRole, a []string) { r.Aliases = a },
	)

	return extractResult, nil
}

func setConfigProbableParents(ctx api.ScrapeContext, parentTypeToConfigMap map[configExternalKey]string, allConfigs []*models.ConfigItem, resultsByConfigID map[string]*v1.ScrapeResult) error {
	for _, ci := range allConfigs {
		if len(ci.Parents) == 0 {
			continue
		}

		scrapeResult := resultsByConfigID[ci.ID]

		for _, parent := range ci.Parents {
			if parent.ExternalID == "" || parent.Type == "" {
				continue
			}

			query := v1.ConfigExternalKey{ExternalID: parent.ExternalID, Type: parent.Type, ScraperID: parent.ScraperID}

			if parentID, found := parentTypeToConfigMap[configExternalKey{
				externalID: parent.ExternalID,
				parentType: parent.Type,
			}]; found {
				if ci.ID == parentID {
					continue
				}
				ci.ProbableParents = append(ci.ProbableParents, parentID)
				if scrapeResult != nil && scrapeResult.Resolved != nil {
					ref := v1.ResolvedConfigRef{Query: query, ID: parentID}
					if parentCI, _ := ctx.TempCache().Get(ctx, parentID); parentCI != nil {
						ref.Name = lo.FromPtr(parentCI.Name)
					}
					scrapeResult.Resolved.Parents = append(scrapeResult.Resolved.Parents, ref)
				}
				continue
			}

			if foundParent, err := ctx.TempCache().Find(ctx, v1.ExternalID{ConfigType: parent.Type, ExternalID: parent.ExternalID, ScraperID: parent.ScraperID}); err != nil {
				return err
			} else if foundParent != nil {
				if ci.ID == foundParent.ID {
					continue
				}
				ci.ProbableParents = append(ci.ProbableParents, foundParent.ID)
				if scrapeResult != nil && scrapeResult.Resolved != nil {
					scrapeResult.Resolved.Parents = append(scrapeResult.Resolved.Parents, v1.ResolvedConfigRef{
						Query: query,
						ID:    foundParent.ID,
						Name:  lo.FromPtr(foundParent.Name),
					})
				}
				continue
			}

			if scrapeResult != nil && scrapeResult.Resolved != nil {
				scrapeResult.Resolved.Parents = append(scrapeResult.Resolved.Parents, v1.ResolvedConfigRef{
					Query: query,
				})
			}
		}
	}

	return nil
}

func setParentForChildren(ctx api.ScrapeContext, allConfigs models.ConfigItems) error {
	var cacheExpiry time.Duration

	// Attempt to get a fixed interval from the schedule so we can set the appropriate cache expiry.
	if parsedSchedule, err := cron.ParseStandard(ctx.ScrapeConfig().Spec.Schedule); err == nil {
		next := parsedSchedule.Next(time.Now())
		cacheExpiry = time.Until(next) * 2
	} else {
		cacheExpiry = 2 * time.Hour
	}

	for _, ci := range allConfigs {
		if len(ci.Children) == 0 {
			// No action required
			continue
		}

		for _, child := range ci.Children {
			if child.ExternalID == "" || child.Type == "" {
				continue
			}

			found, err := ctx.TempCache().Find(ctx, v1.ExternalID{ConfigType: child.Type, ExternalID: child.ExternalID, ScraperID: child.ScraperID})
			if err != nil {
				return err
			} else if found == nil {
				ctx.Logger.Tracef("child:[%s/%s] not found for config [%s]", child.Type, child.ExternalID, ci)
				continue
			}

			childRef := allConfigs.GetByID(found.ID)
			if childRef != nil {
				ParentCache.Set(childRef.ID, ci.ID, cacheExpiry)
				childRef.ParentID = &ci.ID
			}
		}
	}

	return nil
}

func getOrFind(ctx api.ScrapeContext, parentMap map[string]string, id string) string {
	if parent, ok := parentMap[id]; ok {
		return parent
	}
	if parent, _ := ctx.TempCache().Get(ctx, id); parent != nil {
		if parent.ParentID == nil {
			return ""
		}
		return *parent.ParentID
	}
	return ""
}

// getPath returns path till root, it returns false if a cylce is detected
func getPath(ctx api.ScrapeContext, parentMap map[string]string, self string) (string, bool) {
	var paths []string

	for parent := getOrFind(ctx, parentMap, self); parent != ""; parent = getOrFind(ctx, parentMap, parent) {
		// parent == self can happen in recursive hierarchy (eg. flux kustomize refers to the namespace it is created in)
		if slices.Contains(paths, parent) || parent == self {
			return strings.Join(paths, "."), true
		}
		paths = append([]string{parent}, paths...)
	}

	return strings.Join(paths, "."), true
}

func setConfigPaths(ctx api.ScrapeContext, allConfigs []*models.ConfigItem) error {
	if ctx.ScrapeConfig().IsCustom() {
		// TODO: handle full mode
		// When full:true, we have some edge cases.
		return nil
	}

	// Sorting allConfigs on the length of ProbableParents
	// is requred to correctly detect and fix cycles earlier
	// using getPath
	sort.Slice(allConfigs, func(i, j int) bool {
		return len(allConfigs[i].ProbableParents) < len(allConfigs[j].ProbableParents)
	})

	var parentMap = make(map[string]string)
	for _, config := range allConfigs {
		if len(config.ProbableParents) > 0 {
			parentMap[config.ID] = config.ProbableParents[0]
		}
	}

	for _, config := range allConfigs {
		for i := 0; i < len(config.ProbableParents); i++ {
			// If no cycle is detected, we set path and parentID
			path, ok := getPath(ctx, parentMap, config.ID)
			if ok {
				config.Path = path
				// Empty path means root config, where parentID should be nil
				if path != "" {
					config.ParentID = lo.ToPtr(parentMap[config.ID])
				}

				break
			}

			// If a cycle is detected we assume the parent is bad and move to the next
			// probable parent and redo path computation
			parentMap[config.ID] = config.ProbableParents[i]
		}

		if config.ParentID == nil && ctx.PropertyOn(false, "log.missing") && len(config.ProbableParents) > 0 {
			ctx.Logger.Warnf("parent not found for config [%s]", config)
		}
	}
	return nil
}

func linkArtifactsToChanges(ctx api.ScrapeContext, changes []*models.ConfigChange) {
	for _, change := range changes {
		if change.Details == nil {
			continue
		}
		artifacts, ok := change.Details["artifacts"].([]any)
		if !ok {
			continue
		}

		// Resolve the actual change ID from the DB (ON CONFLICT may have used an existing row)
		changeID := change.ID
		if change.ExternalChangeID != nil && *change.ExternalChangeID != "" {
			var dbChange models.ConfigChange
			if err := ctx.DB().Select("id").
				Where("config_id = ? AND external_change_id = ?", change.ConfigID, *change.ExternalChangeID).
				First(&dbChange).Error; err == nil {
				changeID = dbChange.ID
			}
		}
		if changeID == "" {
			continue
		}

		for _, item := range artifacts {
			art, ok := item.(map[string]any)
			if !ok {
				continue
			}
			artID, ok := art["artifactId"].(string)
			if !ok || artID == "" {
				continue
			}
			if err := ctx.DB().Model(&dutyModels.Artifact{}).
				Where("id = ?", artID).
				Update("config_change_id", changeID).Error; err != nil {
				ctx.Logger.V(2).Infof("failed to link artifact %s to change %s: %v", artID, changeID, err)
			}
		}
	}
}
