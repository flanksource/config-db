package v1

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/flanksource/clicky"
	"github.com/flanksource/clicky/api"
	"github.com/flanksource/commons/duration"
	"github.com/flanksource/commons/logger"
	"github.com/flanksource/config-db/utils"

	"github.com/google/uuid"

	"gorm.io/gorm"
)

var AllScraperConfigs = map[string]any{
	"aws":            AWS{},
	"azure":          Azure{},
	"azuredevops":    AzureDevops{},
	"exec":           Exec{},
	"external":       External{},
	"file":           File{},
	"gcp":            GCP{},
	"github":         GitHub{},
	"githubactions":  GitHubActions{},
	"http":           HTTP{},
	"kubernetes":     Kubernetes{},
	"kubernetesfile": KubernetesFile{},
	"logs":           Logs{},
	"postgres":       Postgres{},
	"slack":          Slack{},
	"sql":            SQL{},
	"terraform":      Terraform{},
	"trivy":          Trivy{},
	"playwright":     Playwright{},
}

type ChangeRetentionSpec struct {
	Name  string `json:"name,omitempty"`
	Age   string `json:"age,omitempty"`
	Count int    `json:"count,omitempty"`
}

type TypeRetentionSpec struct {
	Name       string `json:"name,omitempty"`
	CreatedAge string `json:"createdAge,omitempty"`
	UpdatedAge string `json:"updatedAge,omitempty"`
	DeletedAge string `json:"deletedAge,omitempty"`
}

type RetentionSpec struct {
	Changes      []ChangeRetentionSpec `json:"changes,omitempty"`
	Types        []TypeRetentionSpec   `json:"types,omitempty"`
	StaleItemAge string                `json:"staleItemAge,omitempty"`
	// StaleAnalysisAge is the duration after which an analysis that is no longer observed by the scraper
	// is marked as resolved. Defaults to 48h. Use "keep" to disable auto-resolution.
	StaleAnalysisAge string `json:"staleAnalysisAge,omitempty"`
}

func (r RetentionSpec) Merge(other RetentionSpec) RetentionSpec {
	r.Changes = append(r.Changes, other.Changes...)
	r.Types = append(r.Types, other.Types...)
	if r.StaleItemAge == "" && other.StaleItemAge != "" {
		r.StaleItemAge = other.StaleItemAge
	}
	if r.StaleAnalysisAge == "" && other.StaleAnalysisAge != "" {
		r.StaleAnalysisAge = other.StaleAnalysisAge
	}
	return r
}

// ScraperSpec defines the desired state of Config scraper
type ScraperSpec struct {
	// LogLevel sets the log level for the scraper. Supported values are "trace", "debug", "info" Default is "info".
	LogLevel string `json:"logLevel,omitempty" yaml:"logLevel,omitempty"`

	// Schedule is a cron expression for when to run the scraper. Example: `@every 1m`, `0 */6 * * *` (every 6 hours)
	Schedule string `json:"schedule,omitempty" yaml:"schedule,omitempty"`

	// Timeout is the maximum duration for a scrape run. Uses duration strings, e.g. "30m", "1h", "1d".
	Timeout string `json:"timeout,omitempty" yaml:"timeout,omitempty"`

	GCP            []GCP            `json:"gcp,omitempty" yaml:"gcp,omitempty"`
	AWS            []AWS            `json:"aws,omitempty" yaml:"aws,omitempty"`
	File           []File           `json:"file,omitempty" yaml:"file,omitempty"`
	Kubernetes     []Kubernetes     `json:"kubernetes,omitempty" yaml:"kubernetes,omitempty"`
	KubernetesFile []KubernetesFile `json:"kubernetesFile,omitempty" yaml:"kubernetesFile,omitempty"`
	AzureDevops    []AzureDevops    `json:"azureDevops,omitempty" yaml:"azureDevops,omitempty"`
	GitHub         []GitHub         `json:"github,omitempty" yaml:"github,omitempty"`
	GithubActions  []GitHubActions  `json:"githubActions,omitempty" yaml:"githubActions,omitempty"`
	Azure          []Azure          `json:"azure,omitempty" yaml:"azure,omitempty"`
	Postgres       []Postgres       `json:"postgres,omitempty" yaml:"postgres,omitempty"`
	SQL            []SQL            `json:"sql,omitempty" yaml:"sql,omitempty"`
	Slack          []Slack          `json:"slack,omitempty" yaml:"slack,omitempty"`
	Trivy          []Trivy          `json:"trivy,omitempty" yaml:"trivy,omitempty"`
	Terraform      []Terraform      `json:"terraform,omitempty" yaml:"terraform,omitempty"`
	HTTP           []HTTP           `json:"http,omitempty" yaml:"http,omitempty"`
	Clickhouse     []Clickhouse     `json:"clickhouse,omitempty" yaml:"clickhouse,omitempty"`
	Logs           []Logs           `json:"logs,omitempty" yaml:"logs,omitempty"`
	PubSub         []PubSub         `json:"pubsub,omitempty" yaml:"pubsub,omitempty"`
	Exec           []Exec           `json:"exec,omitempty" yaml:"exec,omitempty"`
	Playwright     []Playwright     `json:"playwright,omitempty" yaml:"playwright,omitempty"`
	External       []External       `json:"external,omitempty" yaml:"external,omitempty"`
	System         bool             `json:"system,omitempty" yaml:"system,omitempty"`

	// CRDSync when set to true, will create (or update) the corresponding database record
	// for a config item of the following types
	// - MissionControl::Playbook, MissionControl::ScrapeConfig, MissionControl::Canary
	CRDSync bool `json:"crdSync,omitempty"`

	Retention RetentionSpec `json:"retention,omitempty"`

	// Full flag when set will try to extract out changes from the scraped config.
	Full bool `json:"full,omitempty"`
}

// TimeoutDuration returns the configured scrape timeout, falling back to defaultTimeout.
func (c ScraperSpec) TimeoutDuration(defaultTimeout time.Duration) (time.Duration, error) {
	if c.Timeout == "" {
		return defaultTimeout, nil
	}

	timeout, err := duration.ParseDuration(c.Timeout)
	if err != nil {
		return 0, fmt.Errorf("invalid scraper timeout %q: %w", c.Timeout, err)
	}
	return time.Duration(timeout), nil
}

func (c ScraperSpec) ApplyPlugin(plugins []ScrapePluginSpec) ScraperSpec {
	spec := c.DeepCopy()

	for _, p := range plugins {
		if p.Retention != nil {
			spec.Retention = spec.Retention.Merge(*p.Retention)
		}
	}

	for i := range spec.GCP {
		spec.GCP[i].BaseScraper = spec.GCP[i].BaseScraper.ApplyPlugins(plugins...)
	}

	for i := range spec.AWS {
		spec.AWS[i].BaseScraper = spec.AWS[i].BaseScraper.ApplyPlugins(plugins...)
	}

	for i := range spec.File {
		spec.File[i].BaseScraper = spec.File[i].BaseScraper.ApplyPlugins(plugins...)
	}

	for i := range spec.Kubernetes {
		spec.Kubernetes[i].BaseScraper = spec.Kubernetes[i].BaseScraper.ApplyPlugins(plugins...)
	}

	for i := range spec.KubernetesFile {
		spec.KubernetesFile[i].BaseScraper = spec.KubernetesFile[i].BaseScraper.ApplyPlugins(plugins...)
	}

	for i := range spec.AzureDevops {
		spec.AzureDevops[i].BaseScraper = spec.AzureDevops[i].BaseScraper.ApplyPlugins(plugins...)
	}

	for i := range spec.GitHub {
		spec.GitHub[i].BaseScraper = spec.GitHub[i].BaseScraper.ApplyPlugins(plugins...)
	}

	for i := range spec.GithubActions {
		spec.GithubActions[i].BaseScraper = spec.GithubActions[i].BaseScraper.ApplyPlugins(plugins...)
	}

	for i := range spec.Azure {
		spec.Azure[i].BaseScraper = spec.Azure[i].BaseScraper.ApplyPlugins(plugins...)
	}

	for i := range spec.Postgres {
		spec.Postgres[i].BaseScraper = spec.Postgres[i].BaseScraper.ApplyPlugins(plugins...)
	}

	for i := range spec.SQL {
		spec.SQL[i].BaseScraper = spec.SQL[i].BaseScraper.ApplyPlugins(plugins...)
	}

	for i := range spec.Slack {
		spec.Slack[i].BaseScraper = spec.Slack[i].BaseScraper.ApplyPlugins(plugins...)
	}

	for i := range spec.Trivy {
		spec.Trivy[i].BaseScraper = spec.Trivy[i].BaseScraper.ApplyPlugins(plugins...)
	}

	for i := range spec.Terraform {
		spec.Terraform[i].BaseScraper = spec.Terraform[i].BaseScraper.ApplyPlugins(plugins...)
	}

	for i := range spec.HTTP {
		spec.HTTP[i].BaseScraper = spec.HTTP[i].BaseScraper.ApplyPlugins(plugins...)
	}

	for i := range spec.Logs {
		spec.Logs[i].BaseScraper = spec.Logs[i].BaseScraper.ApplyPlugins(plugins...)
	}

	for i := range spec.Exec {
		spec.Exec[i].BaseScraper = spec.Exec[i].BaseScraper.ApplyPlugins(plugins...)
	}

	for i := range spec.External {
		spec.External[i].BaseScraper = spec.External[i].BaseScraper.ApplyPlugins(plugins...)
	}

	for i := range spec.Playwright {
		spec.Playwright[i].BaseScraper = spec.Playwright[i].BaseScraper.ApplyPlugins(plugins...)
	}

	return *spec
}

func (c ScraperSpec) GenerateName() (string, error) {
	return utils.Hash(c)
}

// IsEmpty ...
func (c ScraperSpec) IsEmpty() bool {
	return len(c.AWS) == 0 && len(c.File) == 0
}

// ParsedLogLevel returns the level requested by spec.logLevel and whether the
// field was set at all. An unrecognised value parses as info.
func (c ScraperSpec) ParsedLogLevel() (logger.LogLevel, bool) {
	level := strings.TrimSpace(c.LogLevel)
	if level == "" {
		return logger.Info, false
	}

	return logger.ParseLevel(nil, level), true
}

// logLevelAtLeast reports whether spec.logLevel asks for at least the given
// verbosity. Silent is excluded: it sorts above trace numerically but means
// "no logs at all".
func (c ScraperSpec) logLevelAtLeast(min logger.LogLevel) bool {
	level, ok := c.ParsedLogLevel()
	return ok && level != logger.Silent && level >= min
}

func (c ScraperSpec) IsTrace() bool {
	return c.logLevelAtLeast(logger.Trace)
}

func (c ScraperSpec) IsDebug() bool {
	return c.logLevelAtLeast(logger.Debug)
}

type ExternalID struct {
	ConfigID   string `json:"config_id,omitempty"`
	ConfigType string `json:"config_type,omitempty"`
	ExternalID string `json:"external_id,omitempty"`

	// Scraper id of the config
	// If left empty, the scraper id is the requester's scraper id.
	// Use `all` to disregard scraper id.
	ScraperID string `json:"scraper_id,omitempty"`

	Labels map[string]string `json:"labels,omitempty"`
}

func (e ExternalID) GetKubernetesUID() string {
	configType := strings.ToLower(e.ConfigType)
	if strings.HasPrefix(configType, "kubernetes::") ||
		strings.HasPrefix(configType, "crossplane::") ||
		strings.HasPrefix(configType, "argo::") ||
		strings.HasPrefix(configType, "flux::") {

		if uuid.Validate(e.ExternalID) == nil {
			return e.ExternalID
		}
	}

	return ""
}

func NormalizeExternalID(externalID string) string {
	return strings.ToLower(strings.TrimSpace(externalID))
}

func (e ExternalID) Find(db *gorm.DB) *gorm.DB {
	query := db.Limit(1).Order("updated_at DESC").Where("deleted_at IS NULL").Where("? = ANY(external_id)", NormalizeExternalID(e.ExternalID))
	if e.ConfigType != "" {
		query = query.Where("type = ?", e.ConfigType)
	}
	if e.ScraperID != "all" && e.ScraperID != "" && !slices.Contains(ScraperLessTypes, e.ConfigType) {
		query = query.Where("scraper_id = ?", e.ScraperID)
	}
	for k, v := range e.Labels {
		query = query.Where("labels ->> ? = ?", k, v)
	}
	return query
}

func (e ExternalID) Key() string {
	return strings.ToLower(fmt.Sprintf("%s|%s|%s", e.ConfigType, NormalizeExternalID(e.ExternalID), e.ScraperID))
}

func (e ExternalID) Pretty() api.Text {
	t := clicky.Text("")
	if e.ConfigType != "" {
		t = t.Append(e.ConfigType, "text-muted").Append("/")
	}
	if e.ConfigID != "" {
		t = t.Append(e.ConfigID)
	} else if e.ExternalID != "" {
		t = t.Append(e.ExternalID)
	}

	if len(e.Labels) > 0 {
		t = t.Append(" labels: ", "text-muted").Append(clicky.Map(e.Labels))
	}

	if e.ScraperID != "" {
		t = t.Append(" scraper: ", "text-muted").Append(e.ScraperID)
	}

	return t
}

func (e ExternalID) String() string {
	return e.Pretty().ANSI()
}

func (e ExternalID) IsEmpty() bool {
	return e.ConfigID == "" && (e.ConfigType == "" || len(e.ExternalID) == 0)
}

type ConfigDeleteReason string

var (
	// DeletedReasonStale is used when a config item doesn't get updated
	// for a period of `staleItemAge`.
	DeletedReasonStale ConfigDeleteReason = "STALE"

	// DeletedReasonFromAttribute is used when a deletion field (& reason)
	// is picked up from the scraped config itself.
	DeletedReasonFromAttribute ConfigDeleteReason = "FROM_ATTRIBUTE"

	// DeletedReasonFromDeleteField is used when a deletion field (& reason)
	// is picked up from the JSONPath expression provided in the scraper config.
	DeletedReasonFromDeleteField ConfigDeleteReason = "FROM_DELETE_FIELD"

	DeleteReasonEvent ConfigDeleteReason = "FROM_EVENT"

	DeleteReasonScraperDeleted ConfigDeleteReason = "SCRAPER_DELETED"
)
