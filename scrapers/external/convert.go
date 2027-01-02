package external

import (
	"github.com/flanksource/duty/models"
	"github.com/lib/pq"
	"github.com/samber/lo"

	v1 "github.com/flanksource/config-db/api/v1"
	"github.com/flanksource/config-db/live/protocol"
)

// convert makes the results of a scrape's records. Who can use what is of the
// whole scrape, and not of one config, so it is a result of its own.
func convert(base v1.BaseScraper, records []protocol.Record) v1.ScrapeResults {
	var results v1.ScrapeResults
	entities := v1.ScrapeResult{BaseScraper: base}
	for _, record := range records {
		switch {
		case record.Config != nil:
			results = append(results, convertConfig(base, *record.Config))
		case record.Change != nil:
			results.AddChange(base, convertChange(*record.Change))
		case record.Analysis != nil:
			results = append(results, v1.ScrapeResult{BaseScraper: base, AnalysisResult: convertAnalysis(*record.Analysis)})
		case record.User != nil:
			entities.ExternalUsers = append(entities.ExternalUsers, models.ExternalUser{
				Aliases: pq.StringArray(record.User.Aliases), Name: record.User.Name, UserType: record.User.Type, Tenant: record.User.Tenant,
				Email: lo.EmptyableToPtr(record.User.Email), CreatedAt: lo.FromPtr(record.User.CreatedAt),
			})
		case record.Group != nil:
			entities.ExternalGroups = append(entities.ExternalGroups, models.ExternalGroup{
				Aliases: pq.StringArray(record.Group.Aliases), Name: record.Group.Name, GroupType: record.Group.Type, Tenant: record.Group.Tenant,
			})
		case record.Role != nil:
			entities.ExternalRoles = append(entities.ExternalRoles, models.ExternalRole{
				Aliases: pq.StringArray(record.Role.Aliases), Name: record.Role.Name, RoleType: record.Role.Type, Tenant: record.Role.Tenant, Description: record.Role.Description,
			})
		case record.Membership != nil:
			entities.ExternalUserGroups = append(entities.ExternalUserGroups, v1.ExternalUserGroup{
				ExternalUserAliases: []string{record.Membership.User}, ExternalGroupAliases: []string{record.Membership.Group},
			})
		case record.Access != nil:
			entities.ConfigAccess = append(entities.ConfigAccess, convertAccess(*record.Access))
		}
	}
	return append(results, entities)
}

func externalID(ref protocol.Ref) v1.ExternalID {
	return v1.ExternalID{ConfigType: ref.Type, ExternalID: ref.ID, ScraperID: ref.Scraper}
}

func convertConfig(base v1.BaseScraper, config protocol.Config) v1.ScrapeResult {
	result := v1.ScrapeResult{
		BaseScraper: base,
		ID:          config.ID,
		Type:        config.Type,
		Name:        config.Name,
		ConfigClass: config.Class,
		Description: config.Description,
		Status:      config.Status,
		Health:      models.Health(config.Health),
		Aliases:     config.Aliases,
		Labels:      v1.JSONStringMap(config.Labels),
		Tags:        v1.JSONStringMap(config.Tags),
		CreatedAt:   config.CreatedAt,
		// A string is stored as the JSON that it is. Decoded, a number past 2^53
		// would be rounded.
		Config: string(config.Config),
	}
	for _, parent := range config.Parents {
		result.Parents = append(result.Parents, v1.ConfigExternalKey{Type: parent.Type, ExternalID: parent.ID, ScraperID: parent.Scraper})
	}
	for _, relationship := range config.Relationships {
		result.RelationshipResults = append(result.RelationshipResults, v1.RelationshipResult{
			ConfigExternalID: externalID(config.Ref()), RelatedExternalID: externalID(relationship.Related), Relationship: relationship.Name,
		})
	}
	return result
}

func convertChange(change protocol.Change) v1.ChangeResult {
	return v1.ChangeResult{
		ExternalID: change.Config.ID, ConfigType: change.Config.Type, ScraperID: change.Config.Scraper,
		ExternalChangeID: change.ID, ChangeType: change.Type, Summary: change.Summary, Severity: change.Severity, Source: change.Source,
		CreatedBy: lo.EmptyableToPtr(change.CreatedBy), CreatedAt: &change.CreatedAt, Details: change.Details,
	}
}

func convertAccess(access protocol.Access) v1.ExternalConfigAccess {
	return v1.ExternalConfigAccess{
		ConfigExternalID: externalID(access.Config), Source: lo.EmptyableToPtr(access.Source),
		ExternalUserAliases: lo.Compact([]string{access.User}), ExternalGroupAliases: lo.Compact([]string{access.Group}), ExternalRoleAliases: []string{access.Role},
	}
}

func convertAnalysis(analysis protocol.Analysis) *v1.AnalysisResult {
	result := &v1.AnalysisResult{
		ExternalAnalysisID: analysis.ID, Analyzer: analysis.Analyzer,
		AnalysisType: models.AnalysisType(analysis.Type), Severity: models.Severity(analysis.Severity), Summary: analysis.Summary,
		Messages: analysis.Messages, Status: analysis.Status, Analysis: analysis.Details, Source: analysis.Analyzer,
	}
	if analysis.Config.Scraper == "" {
		result.ExternalID, result.ConfigType = analysis.Config.ID, analysis.Config.Type
	} else {
		result.ExternalConfigs = []v1.ExternalID{externalID(analysis.Config)}
	}
	return result
}
