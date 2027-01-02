// Package external scrapes with executables that speak flanksource.config/v1.
package external

import (
	gocontext "context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/flanksource/commons-db/connection/plugin"
	transport "github.com/flanksource/commons-db/plugin"

	"github.com/flanksource/config-db/api"
	v1 "github.com/flanksource/config-db/api/v1"
	"github.com/flanksource/config-db/live/host"
	"github.com/flanksource/config-db/live/protocol"
)

// stopTimeout is how long releasing the leases of connections can take.
const stopTimeout = 30 * time.Second

// plugins are the executables this process uses. Those on the search path are
// found when a scrape first needs one, and each is started when it is used.
type plugins struct {
	scrapers    *host.Registry
	connections *plugin.Registry
}

var (
	mu      sync.Mutex
	current *plugins
)

func running() *plugins {
	mu.Lock()
	defer mu.Unlock()
	if current == nil {
		family := protocol.Family()
		current = &plugins{
			scrapers:    host.Open(host.Options{Host: "config-db", Binaries: family.Discover(family.SearchPath())}),
			connections: plugin.Open(plugin.Options{Host: "config-db", Binaries: plugin.Discover(plugin.DefaultSearchPath())}),
		}
	}
	return current
}

// Stop ends the plugins that are running and gives back what they lent. A later
// scrape looks for them again.
func Stop() error {
	mu.Lock()
	stopping := current
	current = nil
	mu.Unlock()
	if stopping == nil {
		return nil
	}
	ctx, cancel := gocontext.WithTimeout(gocontext.Background(), stopTimeout)
	defer cancel()
	return errors.Join(stopping.scrapers.Close(), stopping.connections.Close(ctx))
}

type Scraper struct{}

func (Scraper) CanScrape(spec v1.ScraperSpec) bool { return len(spec.External) > 0 }

func (Scraper) Scrape(ctx api.ScrapeContext) v1.ScrapeResults {
	var results v1.ScrapeResults
	for i, config := range ctx.ScrapeConfig().Spec.External {
		results = append(results, scrape(ctx, running(), i, config)...)
	}
	return results
}

func scrape(ctx api.ScrapeContext, plugins *plugins, index int, config v1.External) v1.ScrapeResults {
	source := fmt.Sprintf("%s external[%d] (%s)", ctx.ScrapeConfig().Name, index, config.Scraper)
	info, err := plugins.scrapers.Info(ctx, config.Scraper)
	if err != nil {
		return failed(fmt.Errorf("%s: %w", source, err))
	}
	rest, credentials, err := splitCredentials(info, config.Config)
	if err != nil {
		return failed(fmt.Errorf("%s: %w", source, err))
	}
	resolver := newResolver(ctx, plugins.connections)
	defer resolver.close()
	values, err := resolver.resolve(credentials)
	if err != nil {
		return failed(fmt.Errorf("%s: %w", source, err))
	}

	key := cursorKey{scraper: ctx.ScraperID(), index: index, plugin: config.Scraper}
	scraped, err := plugins.scrapers.Scrape(ctx, config.Scraper, protocol.ScrapeRequest{Source: source, Config: rest, Credentials: values, Cursor: cursors.start(key)})
	if err != nil {
		if transport.ReasonOf(err) == transport.ReasonAuthRequired {
			err = errors.Join(err, resolver.invalidate(credentials))
		}
		return failed(err)
	}
	if scraped.RateLimitedUntil == nil {
		cursors.reached(key, scraped.Cursor)
	}

	results := convert(config.BaseScraper, scraped.Records)
	refused := false
	for _, problem := range scraped.Errors {
		refused = refused || problem.Reason == transport.ReasonAuthRequired
		results = append(results, failed(fmt.Errorf("%s: %w", source, problem))...)
	}
	if refused {
		if err := resolver.invalidate(credentials); err != nil {
			results = append(results, failed(fmt.Errorf("%s: %w", source, err))...)
		}
	}
	if scraped.RateLimitedUntil != nil {
		results.RateLimited(source, scraped.RateLimitedUntil)
		results[len(results)-1].Partial = true
	}
	return results
}

// failed is a result that keeps what was scraped before from being deleted.
func failed(err error) v1.ScrapeResults {
	return v1.ScrapeResults{{Error: err, Partial: true}}
}

// splitCredentials takes the keys that hold a credential out of a config.
func splitCredentials(info protocol.Info, config json.RawMessage) (json.RawMessage, map[string]json.RawMessage, error) {
	keys := map[string]json.RawMessage{}
	if len(config) > 0 {
		if err := json.Unmarshal(config, &keys); err != nil {
			return nil, nil, errors.New("config is not an object")
		}
	}
	credentials := map[string]json.RawMessage{}
	for _, key := range info.Credentials {
		if value, ok := keys[key]; ok {
			credentials[key] = value
			delete(keys, key)
		}
	}
	rest, err := json.Marshal(keys)
	return rest, credentials, err
}
