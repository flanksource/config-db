package github

import (
	"fmt"
	"strings"
	"time"

	"github.com/flanksource/commons/collections"
	"github.com/flanksource/config-db/api"
	v1 "github.com/flanksource/config-db/api/v1"
	"github.com/flanksource/duty/models"
	"github.com/flanksource/duty/types"
	"github.com/flanksource/is-healthy/pkg/health"
	"github.com/google/go-github/v73/github"
)

const (
	ConfigTypeRepository                = "GitHub::Repository"
	ConfigTypeOrganization              = v1.GitHubOrganizationConfigType
	ConfigTypeAppInstallation           = "GitHub::AppInstallation"
	ConfigTypeCodeSecurityConfiguration = "GitHub::CodeSecurityConfiguration"

	RelationshipGitHubOrganizationRepository                = "GitHubOrganizationRepository"
	RelationshipGitHubOrganizationAppInstallation           = "GitHubOrganizationAppInstallation"
	RelationshipGitHubAppInstallationRepository             = "GitHubAppInstallationRepository"
	RelationshipGitHubOrganizationCodeSecurityConfiguration = "GitHubOrganizationCodeSecurityConfiguration"
	RelationshipGitHubCodeSecurityConfigurationRepository   = "GitHubCodeSecurityConfigurationRepository"
)

type GithubScraper struct{}

func (gh GithubScraper) CanScrape(spec v1.ScraperSpec) bool {
	return len(spec.GitHub) > 0
}

func (gh GithubScraper) Scrape(ctx api.ScrapeContext) v1.ScrapeResults {
	var results v1.ScrapeResults
	organizations := make(map[string]struct{})

	for _, config := range ctx.ScrapeConfig().Spec.GitHub {
		var commitsSince time.Time
		if config.Commits != nil && config.Commits.Enabled {
			maxAge, err := resolveCommitMaxAge(config.Commits.MaxAge)
			if err != nil {
				results.Errorf(err, "invalid GitHub commits configuration")
				continue
			}
			commitsSince = time.Now().Add(-maxAge)
		}

		repositories, rateLimited := resolveRepositoryConfigs(ctx, config, &results)
		if rateLimited {
			return results
		}

		// Configured organizations are scraped first so their richer result claims
		// the seen-set before appendOrganizationResult can add the thin
		// owner-derived one for the same organization.
		results = append(results, scrapeOrganizations(ctx, config, repositories, organizations)...)

		for _, repoConfig := range repositories {
			if err := ctx.Err(); err != nil {
				return results
			}

			repoFullName := fmt.Sprintf("%s/%s", repoConfig.Owner, repoConfig.Repo)
			ctx.Logger.V(2).Infof("scraping GitHub repository: %s", repoFullName)

			client, err := NewGitHubClient(ctx, config, repoConfig.Owner, repoConfig.Repo)
			if err != nil {
				results.Errorf(err, "failed to create GitHub client for %s", repoFullName)
				continue
			}

			if shouldPause, duration, err := client.ShouldPauseForRateLimit(ctx); err != nil {
				results.Errorf(err, "failed to check rate limit for %s", repoFullName)
				continue
			} else if shouldPause {
				resetAt := time.Now().Add(duration)
				return results.RateLimited(
					fmt.Sprintf("GitHub API rate limit for %s", repoFullName),
					&resetAt,
				)
			}

			repo, _, err := client.Client.Repositories.Get(ctx, repoConfig.Owner, repoConfig.Repo)
			if err != nil {
				results.Errorf(err, "failed to get repository metadata for %s", repoFullName)
				continue
			}

			if owner := repositoryOrganizationOwner(repo); owner != nil {
				appendOrganizationResult(&results, organizations, owner)
			}

			externalConfigID := githubRepositoryExternalID(repoConfig.Owner, repoConfig.Repo)

			var alerts *allAlerts
			if config.Security {
				alerts, err = scrapeSecurityAlerts(ctx, client, config, repo, repoFullName)
				if err != nil {
					results.Errorf(err, "failed to scrape security alerts for %s", repoFullName)
				}
			}

			var scorecard *ScorecardResponse
			if config.OpenSSF {
				scorecard, err = scrapeOpenSSFScorecard(ctx, repoConfig)
				if err != nil {
					results.Errorf(err, "failed to fetch OpenSSF scorecard for %s", repoFullName)
				}
			}

			result := buildRepositoryResult(repo, repoConfig, config.BaseScraper, alerts, scorecard)
			if config.Commits != nil && config.Commits.Enabled {
				commitChanges, err := scrapeRepositoryCommits(ctx, client, externalConfigID, commitsSince)
				if err != nil {
					results.Errorf(err, "failed to scrape commits for %s", repoFullName)
				} else {
					result.Changes = commitChanges
				}
			}
			if config.Permissions != nil && config.Permissions.Enabled {
				access, err := fetchRepositoryAccess(ctx, repositoryAccessFetchOptions{
					Client:     client,
					Repository: repo,
				})
				if err != nil {
					results.Errorf(err, "failed to fetch repository permissions for %s", repoFullName)
				} else {
					result.ExternalUsers = access.Users
					result.ExternalGroups = access.Groups
					result.ExternalRoles = access.Roles
					result.ConfigAccess = access.Access
				}
			}
			results = append(results, result)

			openssfCodeScanningURLs := codeScanningURLsByOpenSSFCheckName(externalConfigID, alerts)

			if alerts != nil {
				createAlertAnalyses(ctx, &results, externalConfigID, alerts, scorecard != nil)
			}

			if scorecard != nil {
				createScorecardAnalyses(ctx, &results, externalConfigID, repoConfig, scorecard, openssfCodeScanningURLs)
			}
		}
	}

	return results
}

func resolveRepositoryConfigs(ctx api.ScrapeContext, config v1.GitHub, results *v1.ScrapeResults) ([]v1.GitHubRepository, bool) {
	var resolved []v1.GitHubRepository
	seen := make(map[string]struct{})
	ownerRepos := make(map[string][]*github.Repository)

	for _, repoConfig := range config.Repositories {
		owner := strings.TrimSpace(repoConfig.Owner)
		if owner == "" {
			results.Errorf(fmt.Errorf("owner is required"), "invalid GitHub repository")
			continue
		}

		repoConfig.Owner = owner
		repoConfig.Repo = strings.TrimSpace(repoConfig.Repo)

		if !requiresRepositoryDiscovery(repoConfig) {
			resolved = appendRepositoryConfig(resolved, seen, repoConfig)
			continue
		}

		ownerKey := strings.ToLower(owner)
		repos, ok := ownerRepos[ownerKey]
		if !ok {
			client, err := NewGitHubClient(ctx, config, owner, "")
			if err != nil {
				results.Errorf(err, "failed to create GitHub client for %s", owner)
				continue
			}

			if shouldPause, duration, err := client.ShouldPauseForRateLimit(ctx); err != nil {
				results.Errorf(err, "failed to check rate limit for %s", owner)
				continue
			} else if shouldPause {
				resetAt := time.Now().Add(duration)
				results.RateLimited(fmt.Sprintf("GitHub API rate limit for %s", owner), &resetAt)
				return nil, true
			}

			repos, err = client.ListRepositoriesForOwner(ctx, owner)
			if err != nil {
				results.Errorf(err, "failed to list GitHub repositories for %s", owner)
				continue
			}
			ownerRepos[ownerKey] = repos
		}

		matched := matchingRepositoryConfigs(owner, repoConfig, repos)
		ctx.Logger.V(2).Infof("resolved GitHub repository selector %s/%q with topics %v to %d repositories", owner, repoConfig.Repo, repoConfig.Topics, len(matched))
		for _, repo := range matched {
			resolved = appendRepositoryConfig(resolved, seen, repo)
		}
	}

	return resolved, false
}

func appendRepositoryConfig(repositories []v1.GitHubRepository, seen map[string]struct{}, repo v1.GitHubRepository) []v1.GitHubRepository {
	repo.Owner = strings.TrimSpace(repo.Owner)
	repo.Repo = strings.TrimSpace(repo.Repo)
	if repo.Owner == "" || repo.Repo == "" {
		return repositories
	}

	key := repositoryKey(repo.Owner, repo.Repo)
	if _, ok := seen[key]; ok {
		return repositories
	}

	seen[key] = struct{}{}
	return append(repositories, repo)
}

func repositoryKey(owner, repo string) string {
	return strings.ToLower(strings.TrimSpace(owner) + "/" + strings.TrimSpace(repo))
}

func isRepositorySelector(repo string) bool {
	repo = strings.TrimSpace(repo)
	return repo == "" || strings.Contains(repo, "*") || strings.Contains(repo, ",") || strings.HasPrefix(repo, "!")
}

func requiresRepositoryDiscovery(repo v1.GitHubRepository) bool {
	return isRepositorySelector(repo.Repo) || len(repo.Topics) > 0
}

func splitRepositoryPatterns(repo string) []string {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return []string{"*"}
	}

	var patterns []string
	for _, pattern := range strings.Split(repo, ",") {
		pattern = strings.TrimSpace(pattern)
		if pattern != "" {
			patterns = append(patterns, pattern)
		}
	}

	if len(patterns) == 0 {
		return []string{"*"}
	}

	return patterns
}

func matchingRepositoryConfigs(owner string, selector v1.GitHubRepository, repos []*github.Repository) []v1.GitHubRepository {
	patterns := splitRepositoryPatterns(selector.Repo)
	var matched []v1.GitHubRepository

	for _, repo := range repos {
		if repo.GetArchived() {
			continue
		}

		repoName := repo.GetName()
		if repoName == "" || !collections.MatchItems(repoName, patterns...) || !matchesRepositoryTopics(repo.Topics, selector.Topics) {
			continue
		}

		repoOwner := owner
		if apiOwner := repo.GetOwner().GetLogin(); apiOwner != "" {
			repoOwner = apiOwner
		}

		matched = append(matched, v1.GitHubRepository{Owner: repoOwner, Repo: repoName})
	}

	return matched
}

func matchesRepositoryTopics(topics []string, filters types.MatchExpressions) bool {
	if len(filters) == 0 {
		return true
	}

	patterns := make([]string, len(filters))
	for i, filter := range filters {
		patterns[i] = string(filter)
	}

	if len(topics) == 0 {
		return collections.IsExclusionOnlyPatterns(patterns)
	}

	matched, negated := collections.MatchAny(topics, patterns...)
	return matched && !negated
}

func appendOrganizationResult(results *v1.ScrapeResults, seen map[string]struct{}, owner *github.User) {
	if owner == nil || owner.GetLogin() == "" {
		return
	}

	externalConfigID := githubOrganizationExternalID(owner.GetLogin())
	if _, ok := seen[externalConfigID]; ok {
		return
	}

	seen[externalConfigID] = struct{}{}
	*results = append(*results, buildOrganizationResult(owner))
}

func buildOrganizationResult(owner *github.User) v1.ScrapeResult {
	login := owner.GetLogin()
	externalConfigID := githubOrganizationExternalID(login)

	var properties []*types.Property
	if url := owner.GetHTMLURL(); url != "" {
		properties = append(properties, &types.Property{
			Name:  "URL",
			Type:  "url",
			Text:  url,
			Links: []types.Link{{URL: url, Type: "url"}},
		})
	}

	return v1.ScrapeResult{
		Type:        ConfigTypeOrganization,
		ID:          externalConfigID,
		Name:        login,
		ConfigClass: "Organization",
		Config:      sanitizeActor(owner),
		Tags: v1.JSONStringMap{
			"owner": login,
		},
		CreatedAt:   owner.CreatedAt.GetTime(),
		Properties:  properties,
		ScraperLess: true,
	}
}

func repositoryOrganizationOwner(repo *github.Repository) *github.User {
	if repo == nil ||
		repo.Owner == nil ||
		repo.Owner.GetLogin() == "" ||
		!strings.EqualFold(repo.Owner.GetType(), "Organization") {
		return nil
	}
	return repo.Owner
}

func buildRepositoryResult(
	repo *github.Repository,
	repoConfig v1.GitHubRepository,
	baseScraper v1.BaseScraper,
	alerts *allAlerts,
	scorecard *ScorecardResponse,
) v1.ScrapeResult {
	repoFullName := fmt.Sprintf("%s/%s", repoConfig.Owner, repoConfig.Repo)
	externalConfigID := githubRepositoryExternalID(repoConfig.Owner, repoConfig.Repo)

	var properties []*types.Property
	properties = append(properties, &types.Property{
		Name: "URL",
		Type: "url",
		Text: repo.GetHTMLURL(),
		Links: []types.Link{
			{URL: repo.GetHTMLURL(), Type: "url"},
		},
	})
	properties = append(properties, &types.Property{Name: "Forked", Type: "badge", Text: fmt.Sprintf("%t", repo.GetFork())})
	if license := repo.GetLicense().GetSPDXID(); license != "" {
		properties = append(properties, &types.Property{Name: "License", Type: "badge", Text: license})
	}
	properties = append(properties, &types.Property{Name: "Archived", Type: "badge", Text: fmt.Sprintf("%t", repo.GetArchived())})

	healthStatus := health.HealthStatus{Health: health.HealthHealthy, Ready: true, Message: "No issues"}

	if alerts != nil {
		counts := alerts.counts
		if scorecard != nil {
			counts = alerts.countsExcludingOpenSSFCodeScanning()
		}
		properties = append(properties, alertProperties(counts)...)
		healthStatus = calculateAlertHealthStatus(counts)
	}

	if scorecard != nil {
		properties = append(properties, scorecardProperties(repoConfig.Owner, repoConfig.Repo, scorecard)...)
		if alerts == nil {
			healthStatus = calculateScorecardHealthStatus(scorecard)
		}
	}

	result := v1.ScrapeResult{
		BaseScraper: baseScraper,
		Type:        ConfigTypeRepository,
		ID:          externalConfigID,
		Name:        repoFullName,
		ConfigClass: "Repository",
		Config:      sanitizeRepository(repo),
		Tags: v1.JSONStringMap{
			"owner": repoConfig.Owner,
			"repo":  repoConfig.Repo,
		},
		CreatedAt:  repo.CreatedAt.GetTime(),
		Properties: properties,
	}

	for _, topic := range repo.Topics {
		topic = strings.TrimSpace(topic)
		if topic != "" {
			result.Tags["topic/"+topic] = "true"
		}
	}

	if owner := repositoryOrganizationOwner(repo); owner != nil {
		result.RelationshipResults = append(result.RelationshipResults, githubOrganizationRepositoryRelationship(
			owner.GetLogin(),
			repoConfig.Owner,
			repoConfig.Repo,
		))
		result.Parents = []v1.ConfigExternalKey{{
			Type:       ConfigTypeOrganization,
			ExternalID: githubOrganizationExternalID(owner.GetLogin()),
			ScraperID:  "all",
		}}
	}

	return result.WithHealthStatus(healthStatus)
}

func githubOrganizationRepositoryRelationship(owner, repoOwner, repo string) v1.RelationshipResult {
	return v1.RelationshipResult{
		ConfigExternalID: v1.ExternalID{
			ConfigType: ConfigTypeOrganization,
			ExternalID: githubOrganizationExternalID(owner),
			ScraperID:  "all",
		},
		RelatedExternalID: v1.ExternalID{
			ConfigType: ConfigTypeRepository,
			ExternalID: githubRepositoryExternalID(repoOwner, repo),
		},
		Relationship: RelationshipGitHubOrganizationRepository,
	}
}

func githubOrganizationExternalID(owner string) string {
	return fmt.Sprintf("github/%s", strings.TrimSpace(owner))
}

func githubAppInstallationExternalID(owner string, installationID int64) string {
	return fmt.Sprintf("github/%s/installation/%d", strings.TrimSpace(owner), installationID)
}

func githubCodeSecurityConfigurationExternalID(owner string, configurationID int64) string {
	return fmt.Sprintf("github/%s/code-security-configuration/%d", strings.TrimSpace(owner), configurationID)
}

func githubRepositoryExternalID(owner, repo string) string {
	return fmt.Sprintf("github/%s/%s", strings.TrimSpace(owner), strings.TrimSpace(repo))
}

func alertProperties(counts alertCounts) []*types.Property {
	return []*types.Property{
		{Name: "Critical Alerts", Type: "number", Text: fmt.Sprintf("%d", counts.critical)},
		{Name: "High Alerts", Type: "number", Text: fmt.Sprintf("%d", counts.high)},
		{Name: "Medium Alerts", Type: "number", Text: fmt.Sprintf("%d", counts.medium)},
		{Name: "Low Alerts", Type: "number", Text: fmt.Sprintf("%d", counts.low)},
	}
}

func scorecardProperties(owner, repo string, scorecard *ScorecardResponse) []*types.Property {
	viewerURL := fmt.Sprintf("https://scorecard.dev/viewer/?uri=github.com/%s/%s", owner, repo)
	badgeURL := fmt.Sprintf("%s/projects/github.com/%s/%s/badge", OpenSSFScorecardAPIBase, owner, repo)

	passingChecks := 0
	for _, check := range scorecard.Checks {
		if check.Score >= 7 {
			passingChecks++
		}
	}

	return []*types.Property{
		{Name: "OpenSSF Score", Type: "number", Text: fmt.Sprintf("%.1f", scorecard.Score)},
		{Name: "OpenSSF Passing Checks", Type: "text", Text: fmt.Sprintf("%d/%d", passingChecks, len(scorecard.Checks))},
		{Name: "OpenSSF Badge", Type: "badge", Text: badgeURL, Links: []types.Link{{URL: badgeURL, Type: "badge"}}},
		{Name: "OpenSSF Viewer", Type: "url", Text: viewerURL, Links: []types.Link{{URL: viewerURL, Type: "url"}}},
	}
}

func codeScanningURLsByOpenSSFCheckName(externalConfigID string, alerts *allAlerts) map[string]string {
	if alerts == nil {
		return nil
	}

	urls := make(map[string]string)
	for _, alert := range alerts.codeScanning {
		checkName, ok := openSSFCodeScanningCheckName(alert)
		if !ok || checkName == "" {
			continue
		}
		if _, exists := urls[checkName]; exists {
			continue
		}
		if url := codeScanningAlertURL(externalConfigID, alert); url != "" {
			urls[checkName] = url
		}
	}

	if len(urls) == 0 {
		return nil
	}
	return urls
}

func codeScanningAlertURL(externalConfigID string, alert *github.Alert) string {
	if alert == nil {
		return ""
	}
	if htmlURL := alert.GetHTMLURL(); htmlURL != "" {
		return htmlURL
	}

	repoFullName := strings.TrimPrefix(externalConfigID, "github/")
	if repoFullName == "" || alert.GetNumber() == 0 {
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/security/code-scanning/%d", repoFullName, alert.GetNumber())
}

func isOpenSSFCodeScanningAlert(alert *github.Alert) bool {
	return isScorecardTool(alert.GetTool())
}

func isScorecardTool(tool *github.Tool) bool {
	toolName := strings.ToLower(strings.TrimSpace(tool.GetName()))
	return strings.Contains(toolName, "scorecard")
}

func openSSFCodeScanningCheckName(alert *github.Alert) (string, bool) {
	if !isOpenSSFCodeScanningAlert(alert) {
		return "", false
	}

	if checkName := openSSFCheckNameFromValue(codeScanningRuleDescription(alert)); checkName != "" {
		return checkName, true
	}
	if checkName := openSSFCheckNameFromValue(codeScanningRuleID(alert)); checkName != "" {
		return checkName, true
	}
	return "", false
}

func codeScanningRuleID(alert *github.Alert) string {
	if alert == nil {
		return ""
	}
	if rule := alert.GetRule(); rule != nil {
		if id := strings.TrimSpace(rule.GetID()); id != "" {
			return id
		}
	}
	return strings.TrimSpace(alert.GetRuleID())
}

func codeScanningRuleDescription(alert *github.Alert) string {
	if alert == nil {
		return ""
	}
	if rule := alert.GetRule(); rule != nil {
		if desc := strings.TrimSpace(rule.GetDescription()); desc != "" {
			return desc
		}
	}
	if desc := strings.TrimSpace(alert.GetRuleDescription()); desc != "" {
		return desc
	}
	if rule := alert.GetRule(); rule != nil {
		return strings.TrimSpace(rule.GetName())
	}
	return ""
}

func codeScanningSecuritySeverity(alert *github.Alert) string {
	if alert == nil {
		return ""
	}
	if rule := alert.GetRule(); rule != nil {
		if severity := strings.TrimSpace(rule.GetSecuritySeverityLevel()); severity != "" {
			return severity
		}
	}
	return strings.TrimSpace(alert.GetRuleSeverity())
}

func codeScanningAlertSeverity(alert *github.Alert) string {
	if alert == nil {
		return ""
	}
	if rule := alert.GetRule(); rule != nil {
		if severity := strings.TrimSpace(rule.GetSeverity()); severity != "" {
			return severity
		}
	}
	return strings.TrimSpace(alert.GetRuleSeverity())
}

func openSSFCheckNameFromValue(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if _, ok := checkRiskLevel[value]; ok {
		return value
	}

	normalized := normalizeOpenSSFIdentifier(value)
	for checkName := range checkRiskLevel {
		checkNormalized := normalizeOpenSSFIdentifier(checkName)
		if normalized == checkNormalized || normalized == checkNormalized+"id" {
			return checkName
		}
	}
	return ""
}

func normalizeOpenSSFIdentifier(value string) string {
	replacer := strings.NewReplacer("-", "", "_", "", " ", "", ".", "", "/", "", ":", "")
	return strings.ToLower(replacer.Replace(strings.TrimSpace(value)))
}

func createAlertAnalyses(ctx api.ScrapeContext, results *v1.ScrapeResults, externalConfigID string, alerts *allAlerts, hasOpenSSFScorecard bool) {
	for _, alert := range alerts.dependabot {
		a := results.Analysis(
			fmt.Sprintf("dependabot/%d", alert.GetNumber()),
			ConfigTypeRepository, externalConfigID,
		)
		if externalAnalysisID := alert.GetURL(); externalAnalysisID != "" {
			a.ExternalAnalysisID = externalAnalysisID
		}
		a.AnalysisType = models.AnalysisTypeSecurity
		a.Severity = mapGitHubSeverity(alert.SecurityAdvisory.GetSeverity())
		a.Source = "GitHub Dependabot"
		a.Analyzer = alert.GetDependency().GetPackage().GetEcosystem()
		a.Summary = alert.SecurityAdvisory.GetSummary()
		a.Status = alert.GetState()
		if t := alert.CreatedAt.GetTime(); t != nil {
			a.FirstObserved = t
		}
		if t := alert.UpdatedAt.GetTime(); t != nil {
			a.LastObserved = t
		}
		a.Message(alert.SecurityAdvisory.GetDescription())
		a.Analysis, _ = collections.ToJSONMap(alert)

		if htmlURL := alert.GetHTMLURL(); htmlURL != "" {
			a.Properties = append(a.Properties, &types.Property{
				Name:  "URL",
				Text:  htmlURL,
				Type:  "url",
				Links: []types.Link{{URL: htmlURL, Type: "url"}},
			})
		}
		if cve := alert.SecurityAdvisory.GetCVEID(); cve != "" {
			a.Properties = append(a.Properties, &types.Property{
				Name:  "CVE ID",
				Text:  cve,
				Type:  "badge",
				Links: []types.Link{{URL: "https://nvd.nist.gov/vuln/detail/" + cve, Type: "url"}},
			})
		}
		if ghsa := alert.SecurityAdvisory.GetGHSAID(); ghsa != "" {
			a.Properties = append(a.Properties, &types.Property{
				Name:  "GHSA ID",
				Text:  ghsa,
				Type:  "badge",
				Links: []types.Link{{URL: "https://github.com/advisories/" + ghsa, Type: "url"}},
			})
		}
		if cvss := alert.SecurityAdvisory.GetCVSS(); cvss != nil {
			if score := cvss.GetScore(); score != nil {
				scoreInt := int64(*score * 10)
				maxScore := int64(100)
				a.Properties = append(a.Properties, &types.Property{
					Name:  "CVSS Score",
					Value: &scoreInt,
					Max:   &maxScore,
					Type:  "badge",
					Color: badgeColorInverted(scoreInt, maxScore),
				})
			}

		}
		for _, cwe := range alert.SecurityAdvisory.CWEs {
			if cweID := cwe.GetCWEID(); cweID != "" {
				var links []types.Link
				if strings.HasPrefix(cweID, "CWE-") && len(cweID) > 4 {
					cweURL := fmt.Sprintf("https://cwe.mitre.org/data/definitions/%s.html", cweID[4:])
					links = []types.Link{{URL: cweURL, Type: "url"}}
				}
				a.Properties = append(a.Properties, &types.Property{
					Name:  cweID,
					Text:  fmt.Sprintf("%s: %s", cweID, cwe.GetName()),
					Type:  "badge",
					Links: links,
				})
			}
		}
		if dep := alert.GetDependency(); dep != nil {
			if pkg := dep.GetPackage(); pkg != nil {
				a.Properties = append(a.Properties, &types.Property{
					Name: "Package",
					Text: fmt.Sprintf("%s (%s)", pkg.GetName(), pkg.GetEcosystem()),
					Type: "badge",
				})
			}
			if scope := dep.GetScope(); scope != "" {
				a.Properties = append(a.Properties, &types.Property{
					Name: "Dependency Scope",
					Text: scope,
					Type: "badge",
				})
			}
		}
		if vuln := alert.GetSecurityVulnerability(); vuln != nil {
			if versionRange := vuln.GetVulnerableVersionRange(); versionRange != "" {
				a.Properties = append(a.Properties, &types.Property{
					Name: "Vulnerable Versions",
					Text: versionRange,
					Type: "badge",
				})
			}
			if patched := vuln.GetFirstPatchedVersion(); patched != nil {
				if ver := patched.GetIdentifier(); ver != "" {
					a.Properties = append(a.Properties, &types.Property{
						Name:  "Patched Version",
						Text:  ver,
						Type:  "badge",
						Color: "bg-green-100 border-green-200 text-green-800",
					})
				}
			}
		}
	}

	for _, alert := range alerts.codeScanning {
		ruleID := codeScanningRuleID(alert)
		ruleDescription := codeScanningRuleDescription(alert)
		if hasOpenSSFScorecard && isOpenSSFCodeScanningAlert(alert) {
			checkName, _ := openSSFCodeScanningCheckName(alert)
			ctx.Debugf(
				"skipping OpenSSF Scorecard code scanning alert %d (covered by OpenSSF API): check=%s rule=%s tool=%s",
				alert.GetNumber(),
				checkName,
				ruleDescription,
				alert.GetTool().GetName(),
			)
			continue
		}

		a := results.Analysis(
			fmt.Sprintf("code-scanning/%d", alert.GetNumber()),
			ConfigTypeRepository, externalConfigID,
		)
		if externalAnalysisID := alert.GetURL(); externalAnalysisID != "" {
			a.ExternalAnalysisID = externalAnalysisID
		}
		a.AnalysisType = models.AnalysisTypeSecurity
		a.Severity = mapGitHubSeverity(codeScanningSecuritySeverity(alert))
		a.Source = "GitHub Code Scanning"
		a.Analyzer = ruleID
		a.Summary = ruleDescription
		a.Status = alert.GetState()
		if alert.CreatedAt != nil {
			t := alert.CreatedAt.Time
			a.FirstObserved = &t
		}
		if alert.UpdatedAt != nil {
			t := alert.UpdatedAt.Time
			a.LastObserved = &t
		}
		a.Message(alert.GetMostRecentInstance().GetMessage().GetText())
		a.Analysis, _ = collections.ToJSONMap(alert)

		if codeScanningURL := codeScanningAlertURL(externalConfigID, alert); codeScanningURL != "" {
			a.Properties = append(a.Properties, &types.Property{
				Name:  "URL",
				Text:  codeScanningURL,
				Type:  "url",
				Links: []types.Link{{URL: codeScanningURL, Type: "url"}},
			})
		}
		if tool := alert.GetTool(); tool != nil {
			toolText := tool.GetName()
			if ver := tool.GetVersion(); ver != "" {
				toolText = fmt.Sprintf("%s %s", toolText, ver)
			}
			a.Properties = append(a.Properties, &types.Property{
				Name: "Tool",
				Text: toolText,
				Type: "badge",
			})
		}
	}

	for _, alert := range alerts.secretScanning {
		a := results.Analysis(
			fmt.Sprintf("secret-scanning/%d", alert.GetNumber()),
			ConfigTypeRepository, externalConfigID,
		)
		if externalAnalysisID := alert.GetURL(); externalAnalysisID != "" {
			a.ExternalAnalysisID = externalAnalysisID
		}
		a.AnalysisType = models.AnalysisTypeSecurity
		a.Severity = models.SeverityHigh
		a.Source = "GitHub Secret Scanning"
		a.Analyzer = alert.GetSecretType()
		a.Summary = fmt.Sprintf("Exposed %s secret", alert.GetSecretType())
		a.Status = alert.GetState()
		if alert.CreatedAt != nil {
			t := alert.CreatedAt.Time
			a.FirstObserved = &t
		}
		if alert.UpdatedAt != nil {
			t := alert.UpdatedAt.Time
			a.LastObserved = &t
		}
		a.Analysis, _ = collections.ToJSONMap(alert)

		if htmlURL := alert.GetHTMLURL(); htmlURL != "" {
			a.Properties = append(a.Properties, &types.Property{
				Name:  "URL",
				Text:  htmlURL,
				Type:  "url",
				Links: []types.Link{{URL: htmlURL, Type: "url"}},
			})
		}
		if displayName := alert.GetSecretTypeDisplayName(); displayName != "" {
			a.Properties = append(a.Properties, &types.Property{
				Name: "Secret Type",
				Text: displayName,
				Type: "badge",
			})
		}
		if validity := alert.GetValidity(); validity != "" {
			color := ""
			switch validity {
			case "active":
				color = "bg-red-100 border-red-200 text-red-800"
			case "inactive":
				color = "bg-green-100 border-green-200 text-green-800"
			}
			a.Properties = append(a.Properties, &types.Property{
				Name:  "Validity",
				Text:  validity,
				Type:  "badge",
				Color: color,
			})
		}
		if alert.GetPubliclyLeaked() {
			a.Properties = append(a.Properties, &types.Property{
				Name:  "Publicly Leaked",
				Text:  "yes",
				Type:  "badge",
				Color: "bg-red-100 border-red-200 text-red-800",
			})
		}
		if alert.GetPushProtectionBypassed() {
			a.Properties = append(a.Properties, &types.Property{
				Name:  "Push Protection Bypassed",
				Text:  "yes",
				Type:  "badge",
				Color: "bg-orange-100 border-orange-200 text-orange-800",
			})
		}
	}
}

// badgeColor returns muted Tailwind classes for a "higher is better" ratio.
// Used for scores like OpenSSF where a high value is good.
func badgeColor(value, max int64) string {
	if max <= 0 {
		return ""
	}
	ratio := float64(value) / float64(max) * 100
	switch {
	case ratio > 80:
		return "bg-green-100 border-green-200 text-green-800"
	case ratio > 50:
		return "bg-yellow-100 border-yellow-200 text-yellow-800"
	case ratio > 30:
		return "bg-orange-100 border-orange-200 text-orange-800"
	default:
		return "bg-red-100 border-red-200 text-red-800"
	}
}

// badgeColorInverted returns muted Tailwind classes for a "lower is better" ratio.
// Used for scores like CVSS where a high value means higher risk.
func badgeColorInverted(value, max int64) string {
	if max <= 0 {
		return ""
	}
	ratio := float64(value) / float64(max) * 100
	switch {
	case ratio > 80:
		return "bg-red-100 border-red-200 text-red-800"
	case ratio > 50:
		return "bg-orange-100 border-orange-200 text-orange-800"
	case ratio > 30:
		return "bg-yellow-100 border-yellow-200 text-yellow-800"
	default:
		return "bg-green-100 border-green-200 text-green-800"
	}
}

func mapGitHubSeverity(severity string) models.Severity {
	switch severity {
	case "critical":
		return models.SeverityCritical
	case "high":
		return models.SeverityHigh
	case "medium":
		return models.SeverityMedium
	case "low":
		return models.SeverityLow
	default:
		return models.SeverityInfo
	}
}
