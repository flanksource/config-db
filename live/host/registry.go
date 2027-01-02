// Package host runs the scrapers that are executables (see package protocol).
package host

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/flanksource/commons/logger"

	"github.com/flanksource/commons-db/plugin"

	"github.com/flanksource/config-db/live/protocol"
)

// stopGrace is how long a plugin has to end a scrape its host cancelled.
const stopGrace = 10 * time.Second

type Options struct {
	// Binaries are the plugins to use, normally what protocol.Family's Discover finds.
	Binaries []plugin.Binary
	// Host names this program to its plugins.
	Host string
	// Idle is how long an unused plugin keeps running; 0 is five minutes.
	Idle time.Duration
	// Start is how long a plugin has to say what it is; 0 is one minute.
	Start time.Duration
}

// Registry is the scrapers a host's plugins add. It starts a plugin when it is
// first asked something, and is safe for concurrent use.
type Registry struct{ clients map[string]*client }

type client struct {
	*plugin.Client

	mu      sync.Mutex
	info    protocol.Info
	scrapes map[string]*collected
}

// collected is what a scrape sent. Its plugin's reader alone adds to it, and is
// done when the scrape is answered.
type collected struct {
	records []protocol.Record
	// broken is the first thing the plugin did against the protocol.
	broken error
}

// Scraped is what a scrape found.
type Scraped struct {
	protocol.Result
	Records []protocol.Record
}

func Open(options Options) *Registry {
	registry := &Registry{clients: map[string]*client{}}
	for _, binary := range options.Binaries {
		c := &client{scrapes: map[string]*collected{}}
		c.Client = plugin.NewClient(plugin.ClientOptions{
			Binary: binary, Protocol: protocol.Protocol, Host: options.Host, Idle: options.Idle, Start: options.Start,
			Grace: stopGrace, Accept: c.accept, OnNotification: c.notified,
		})
		registry.clients[binary.Type] = c
	}
	return registry
}

func (c *client) accept(answer json.RawMessage) error {
	var info protocol.Info
	if err := json.Unmarshal(answer, &info); err != nil {
		return fmt.Errorf("its answer to %s is not a scraper: %w", plugin.MethodInitialize, err)
	}
	if typ := c.Binary().Type; info.Type != typ {
		return fmt.Errorf("its name says it adds scraper %q, and it says %q", typ, info.Type)
	}
	if err := info.Validate(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.info = info
	return nil
}

func (c *client) notified(method string, params json.RawMessage) {
	if method != protocol.NotifyRecords {
		logger.Debugf("%s notified of %s, which this host does not know", c.Binary().Path, method)
		return
	}
	// The records are decoded apart, so that their scrape hears what is wrong with them.
	var batch struct {
		RunID   string            `json:"runId"`
		Records []json.RawMessage `json:"records"`
	}
	if err := json.Unmarshal(params, &batch); err != nil {
		logger.Warnf("%s sent a %s that does not decode", c.Binary().Path, method)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	scrape := c.scrapes[batch.RunID]
	if scrape == nil || scrape.broken != nil {
		return // it was cancelled, or has failed
	}
	for _, raw := range batch.Records {
		var record protocol.Record
		if err := json.Unmarshal(raw, &record); err != nil {
			scrape.broken = fmt.Errorf("sent a record that does not decode: %w", err)
			return
		}
		if err := record.Validate(); err != nil {
			scrape.broken = fmt.Errorf("sent a wrong record: %w", err)
			return
		}
		scrape.records = append(scrape.records, record)
	}
}

// Types are the scrapers the plugins add.
func (r *Registry) Types() []string { return slices.Sorted(maps.Keys(r.clients)) }

func (r *Registry) client(typ string) (*client, error) {
	if c, ok := r.clients[typ]; ok {
		return c, nil
	}
	return nil, fmt.Errorf("there is no scraper %q: no %s%s executable is in %s or $PATH", typ, protocol.Prefix, typ, protocol.DirVariable)
}

// Info is what the plugin for typ says of it.
func (r *Registry) Info(ctx context.Context, typ string) (protocol.Info, error) {
	c, err := r.client(typ)
	if err != nil {
		return protocol.Info{}, err
	}
	if err := c.Start(ctx); err != nil {
		return protocol.Info{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.info, nil
}

// Scrape runs the scraper typ until it is done or ctx ends. A plugin that did
// not send what it says it did has failed, and nothing of it is returned.
func (r *Registry) Scrape(ctx context.Context, typ string, request protocol.ScrapeRequest) (*Scraped, error) {
	c, err := r.client(typ)
	if err != nil {
		return nil, err
	}
	request.RunID = rand.Text()
	scrape := &collected{}
	c.mu.Lock()
	c.scrapes[request.RunID] = scrape
	c.mu.Unlock()

	var response protocol.ScrapeResponse
	err = c.Call(ctx, protocol.MethodScrape, request, &response)

	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.scrapes, request.RunID)
	if scrape.broken != nil {
		return nil, fmt.Errorf("%s: %s: it %w", c.Binary().Path, request.Source, scrape.broken)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", request.Source, err)
	}
	if response.Records != len(scrape.records) {
		return nil, fmt.Errorf("%s: %s: it says it sent %d records, and %d arrived", c.Binary().Path, request.Source, response.Records, len(scrape.records))
	}
	return &Scraped{Result: response.Result, Records: scrape.records}, nil
}

// Close stops the plugins.
func (r *Registry) Close() error {
	var problems []error
	for _, c := range r.clients {
		problems = append(problems, c.Close())
	}
	return errors.Join(problems...)
}
