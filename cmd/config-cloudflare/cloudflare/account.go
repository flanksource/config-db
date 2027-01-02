package cloudflare

import (
	"encoding/json"
	"strings"
	"sync"

	"github.com/flanksource/commons-db/cloud/cloudflare/inventory"

	"github.com/flanksource/config-db/live/protocol"
)

// Types of the configs that are scraped.
const (
	typeAccount     = "Cloudflare::Account"
	typeZone        = "Cloudflare::Zone"
	typeDNSRecord   = "Cloudflare::DNSRecord"
	typeRuleset     = "Cloudflare::Ruleset"
	typeWorker      = "Cloudflare::Worker"
	typePages       = "Cloudflare::PagesProject"
	typeR2          = "Cloudflare::R2Bucket"
	typeKV          = "Cloudflare::KVNamespace"
	typeD1          = "Cloudflare::D1Database"
	typeQueue       = "Cloudflare::Queue"
	typeApplication = "Cloudflare::AccessApplication"
	typeTunnel      = "Cloudflare::Tunnel"
)

var configTypes = []protocol.ConfigType{
	{Type: typeAccount},
	{Type: typeZone, Parents: []string{typeAccount}},
	{Type: typeDNSRecord, Parents: []string{typeZone, typeAccount}},
	{Type: typeRuleset, Parents: []string{typeZone, typeAccount}},
	{Type: typeWorker, Parents: []string{typeAccount}},
	{Type: typePages, Parents: []string{typeAccount}},
	{Type: typeR2, Parents: []string{typeAccount}},
	{Type: typeKV, Parents: []string{typeAccount}},
	{Type: typeD1, Parents: []string{typeAccount}},
	{Type: typeQueue, Parents: []string{typeAccount}},
	{Type: typeApplication, Parents: []string{typeAccount}},
	{Type: typeTunnel, Parents: []string{typeAccount}},
}

// The IDs of configs. Most of Cloudflare's own are unique, and some are only
// names, so that each has its account and kind too.
func accountID(account string) string { return "cloudflare://" + account }
func id(account, kind, of string) string {
	return accountID(account) + "/" + kind + "/" + of
}

// accountScrape is what is known of one account so far.
type accountScrape struct {
	*scrape
	account inventory.Account
	tags    map[string]string
	zones   []inventory.Zone

	mu sync.Mutex
	// workerConfigs are sent last, once every zone had its routes read.
	workerConfigs map[string]*protocol.Config
	// targets are the configs that serve a hostname, by that hostname.
	targets map[string]protocol.Ref
}

func (a *accountScrape) id(kind, of string) string { return id(a.account.ID, kind, of) }

// newConfig is one with what all of an account have.
func (a *accountScrape) newConfig(typ, id, name string, raw json.RawMessage) protocol.Config {
	return protocol.Config{
		ID: id, Type: typ, Name: name, Class: strings.TrimPrefix(typ, "Cloudflare::"), Tags: a.tags, Config: raw,
		Parents: []protocol.Ref{{Type: typeAccount, ID: accountID(a.account.ID)}},
	}
}

// serves says that ref is what answers at hostname.
func (a *accountScrape) serves(hostname string, ref protocol.Ref) {
	if hostname == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.targets == nil {
		a.targets = map[string]protocol.Ref{}
	}
	a.targets[strings.ToLower(hostname)] = ref
}

func (a *accountScrape) servedBy(hostname string) (protocol.Ref, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	ref, ok := a.targets[strings.ToLower(strings.TrimSuffix(hostname, "."))]
	return ref, ok
}

// relate adds a relationship to a Worker, when it is one that was read.
func (a *accountScrape) relate(worker string, relationship protocol.Relationship) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if config := a.workerConfigs[worker]; config != nil {
		config.Relationships = append(config.Relationships, relationship)
	}
}

// person is the alias of a user by email, which is what other scrapers know
// them by too.
func person(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

// entity sends a user, group or role the first time that alias is used.
func (s *scrape) entity(alias string, record protocol.Record) error {
	s.mu.Lock()
	known := s.entities[alias]
	s.entities[alias] = true
	s.mu.Unlock()
	if known {
		return nil
	}
	return s.emit(record)
}
