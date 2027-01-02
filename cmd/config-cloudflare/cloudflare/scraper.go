// Package cloudflare scrapes Cloudflare accounts.
package cloudflare

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/time/rate"

	"github.com/flanksource/commons-db/cloud/cloudflare"
	"github.com/flanksource/commons-db/cloud/cloudflare/inventory"
	"github.com/flanksource/commons-db/plugin"
	"github.com/flanksource/commons-db/types"
	"github.com/flanksource/commons/duration"

	"github.com/flanksource/config-db/live/protocol"
)

const (
	// Cloudflare refuses everything of a user for five minutes once they made 1200
	// requests in five. This leaves some for whatever else uses the same user.
	requestsPerSecond = 1000.0 / 300
	burst             = 50
	// concurrency is how many zones, or accounts' resources, are read at once.
	concurrency = 8

	defaultAuditSince = 7 * 24 * time.Hour
)

// Parts of an account that a config can include.
const (
	includeZones    = "zones"
	includePlatform = "platform"
	includeAccess   = "access"
	includeAudit    = "audit"
	includeWAF      = "waf"
)

var parts = []string{includeZones, includePlatform, includeAccess, includeAudit, includeWAF}

//go:embed schema.json
var schema json.RawMessage

// Config is the scraper's configuration. schema.json describes it.
type Config struct {
	Accounts []string `json:"accounts"`
	Zones    []string `json:"zones"`
	Include  []string `json:"include"`
	AuditLog struct {
		Since string `json:"since"`
	} `json:"auditLog"`
	Endpoint string `json:"endpoint"`
}

func (c Config) validate() error {
	for _, part := range c.Include {
		if !slices.Contains(parts, part) {
			return fmt.Errorf("include has %q, which is not one of %s", part, strings.Join(parts, ", "))
		}
	}
	for _, pattern := range slices.Concat(c.Zones, c.Accounts) {
		if _, err := path.Match(pattern, ""); err != nil {
			return fmt.Errorf("%q is not a pattern: %w", pattern, err)
		}
	}
	_, err := c.auditSince()
	return err
}

func (c Config) includes(part string) bool {
	return len(c.Include) == 0 || slices.Contains(c.Include, part)
}

func (c Config) auditSince() (time.Duration, error) {
	if c.AuditLog.Since == "" {
		return defaultAuditSince, nil
	}
	since, err := duration.ParseDuration(c.AuditLog.Since)
	if err != nil {
		return 0, fmt.Errorf("auditLog.since: %w", err)
	}
	return time.Duration(since), nil
}

// matches reports whether any of names is one that patterns has. No patterns
// have every name.
func matches(patterns []string, names ...string) bool {
	return len(patterns) == 0 || slices.ContainsFunc(patterns, func(pattern string) bool {
		return slices.ContainsFunc(names, func(name string) bool {
			matched, _ := path.Match(strings.ToLower(pattern), strings.ToLower(name)) // validate refused a wrong one
			return matched
		})
	})
}

// Scraper is the cloudflare scraper.
type Scraper struct{}

func (Scraper) Info() protocol.Info {
	return protocol.Info{Type: "cloudflare", Label: "Cloudflare", Icon: "cloudflare", Schema: schema, ConfigTypes: configTypes, Credentials: []string{"token"}}
}

func (Scraper) Scrape(ctx context.Context, request protocol.ScrapeRequest, emit protocol.Emit) (protocol.Result, error) {
	config, err := protocol.DecodeConfig[Config](request)
	if err != nil {
		return protocol.Result{}, err
	}
	if err := config.validate(); err != nil {
		return protocol.Result{}, fmt.Errorf("the config of %s is wrong: %w", request.Source, err)
	}
	limiter := rate.NewLimiter(requestsPerSecond, burst)
	api, err := inventory.New(inventory.Options{Token: types.EnvVar{ValueStatic: request.Credentials["token"]}, Endpoint: config.Endpoint, Wait: limiter.Wait})
	if err != nil {
		return protocol.Result{}, err
	}
	s := &scrape{config: config, api: api, emit: emit, now: time.Now().UTC(), entities: map[string]bool{}}
	if s.cursor, err = parseCursor(request.Cursor); err != nil {
		return protocol.Result{}, err
	}
	s.next = maps.Clone(s.cursor) // an account whose audit log is not read stays where it was
	err = s.run(ctx)
	if errors.Is(err, errRateLimited) {
		// What could not be read is not an error of its own then: it was not asked for.
		return protocol.Result{RateLimitedUntil: &s.limitedUntil}, nil
	}
	if err != nil {
		return protocol.Result{}, err
	}
	return protocol.Result{Cursor: s.next.String(), Errors: s.problems}, nil
}

// errRateLimited ends a scrape: Cloudflare refuses every further request.
var errRateLimited = errors.New("over the rate limit")

// scrape is one run.
type scrape struct {
	config Config
	api    *inventory.Inventory
	emit   protocol.Emit
	now    time.Time
	cursor cursor

	mu           sync.Mutex
	problems     []protocol.ResourceError
	limitedUntil time.Time
	next         cursor
	// entities are the users, groups and roles that were sent, by alias.
	entities map[string]bool
}

func (s *scrape) run(ctx context.Context) error {
	accounts, err := s.api.Accounts(ctx)
	if err != nil {
		if err := s.failed("accounts", "Account Settings Read", "", err); err != nil {
			return err
		}
		return nil
	}
	found := false
	for _, account := range accounts {
		if !matches(s.config.Accounts, account.ID, account.Name) {
			continue
		}
		found = true
		if err := s.account(ctx, account); err != nil {
			return err
		}
	}
	if !found {
		return fmt.Errorf("the token can see %d accounts, and none of them is one to scrape", len(accounts))
	}
	return nil
}

func (s *scrape) account(ctx context.Context, account inventory.Account) error {
	a := &accountScrape{scrape: s, account: account, tags: map[string]string{"account": account.Name}}
	root := a.newConfig(typeAccount, accountID(account.ID), account.Name, account.Raw)
	root.Class, root.Parents, root.CreatedAt = "Account", nil, account.CreatedOn
	root.Aliases = []string{account.ID}
	if err := s.emit(protocol.Record{Config: &root}); err != nil {
		return err
	}

	// Zones are always listed: a token or the audit log can be about one.
	zones, err := s.api.Zones(ctx, account.ID)
	if err != nil {
		if err := s.failed("zones of "+account.Name, "Zone Read", "", err); err != nil {
			return err
		}
	}
	for _, zone := range zones {
		if matches(s.config.Zones, zone.ID, zone.Name) {
			a.zones = append(a.zones, zone)
		}
	}

	// What DNS records and routes point at is read before they are.
	steps := [][]step{{}, {}}
	if s.config.includes(includePlatform) {
		steps[0] = append(steps[0], a.workers, a.pages, a.buckets, a.namespaces, a.databases, a.queues)
	}
	if s.config.includes(includeAccess) {
		steps[0] = append(steps[0], a.tunnels, a.members, a.tokens, a.applications)
	}
	if s.config.includes(includeZones) || s.config.includes(includePlatform) || s.config.includes(includeWAF) {
		for _, zone := range a.zones {
			steps[1] = append(steps[1], func(ctx context.Context) error { return a.zone(ctx, zone) })
		}
	}
	for _, together := range steps {
		if err := runAll(ctx, together); err != nil {
			return err
		}
	}
	if err := a.sendWorkers(); err != nil {
		return err
	}
	if s.config.includes(includeAudit) {
		return a.audit(ctx)
	}
	return nil
}

type step func(ctx context.Context) error

func runAll(ctx context.Context, steps []step) error {
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(concurrency)
	for _, step := range steps {
		group.Go(func() error { return step(ctx) })
	}
	return group.Wait()
}

// failed records that a resource could not be read, and returns an error only
// when nothing else can be either. permission is what reading it takes, and part
// is what to leave out of include to do without it.
func (s *scrape) failed(resource, permission, part string, err error) error {
	var refused *cloudflare.APIError
	if !errors.As(err, &refused) {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		refused = &cloudflare.APIError{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	problem := protocol.ResourceError{Resource: resource, Message: err.Error()}
	switch refused.StatusCode {
	case http.StatusTooManyRequests:
		wait := refused.RetryAfter
		if wait == 0 {
			wait = 5 * time.Minute
		}
		s.limitedUntil = time.Now().Add(wait).UTC()
		return errRateLimited
	case http.StatusUnauthorized:
		return plugin.Refuse(plugin.ReasonAuthRequired, "%s: Cloudflare does not accept the token: %s", resource, refused.Message)
	case http.StatusForbidden:
		problem.Reason = plugin.ReasonDenied
		problem.Message += fmt.Sprintf(" (the token needs the permission %q", permission)
		if part != "" {
			problem.Message += fmt.Sprintf(", or leave %q out of include", part)
		}
		problem.Message += ")"
	}
	s.problems = append(s.problems, problem)
	return nil
}
