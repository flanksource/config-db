// Package configtest checks that an executable keeps flanksource.config/v1, and
// has a fake scraper that does.
package configtest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/flanksource/commons-db/plugin"

	"github.com/flanksource/config-db/live/host"
	"github.com/flanksource/config-db/live/protocol"
)

type Options struct {
	Binary plugin.Binary
	// Config is one that the scraper can scrape without an error.
	Config      json.RawMessage
	Credentials map[string]string
}

// Check scrapes once and returns everything the plugin does wrong, joined. The
// host itself refuses records that are wrong each by itself; this is about them
// together.
func Check(ctx context.Context, options Options) error {
	registry := host.Open(host.Options{Binaries: []plugin.Binary{options.Binary}, Host: "configtest"})
	info, err := registry.Info(ctx, options.Binary.Type)
	if err != nil {
		return errors.Join(err, registry.Close())
	}
	problems := []error{unknownKey(ctx, registry, options)}
	if info.Label == "" {
		problems = append(problems, errors.New("initialize: the scraper has no label"))
	}
	scraped, err := registry.Scrape(ctx, options.Binary.Type, protocol.ScrapeRequest{Source: "configtest", Config: options.Config, Credentials: options.Credentials})
	if err != nil {
		return errors.Join(append(problems, err, registry.Close())...)
	}
	for _, failed := range scraped.Errors {
		problems = append(problems, failed)
	}
	if until := scraped.RateLimitedUntil; until != nil {
		problems = append(problems, fmt.Errorf("the scrape was cut short by a rate limit, until %s", until.Format(time.RFC3339)))
	}
	problems = append(problems, records(info, scraped.Records)...)
	problems = append(problems, secrets(options.Credentials, scraped.Records)...)
	return errors.Join(append(problems, registry.Close())...)
}

func unknownKey(ctx context.Context, registry *host.Registry, options Options) error {
	const key = "configtest-unknown"
	request := protocol.ScrapeRequest{Source: "configtest", Config: json.RawMessage(`{"` + key + `":1}`), Credentials: options.Credentials}
	_, err := registry.Scrape(ctx, options.Binary.Type, request)
	if err == nil {
		return errors.New("scrape: a config with an unknown key is not refused")
	}
	if !strings.Contains(err.Error(), key) {
		return fmt.Errorf("scrape: a config with an unknown key is refused, but not for that key: %w", err)
	}
	return nil
}

func records(info protocol.Info, all []protocol.Record) []error {
	var problems []error
	configs, ids := map[protocol.Ref]bool{}, map[string]string{}
	parents := map[string][]string{}
	for _, configType := range info.ConfigTypes {
		parents[configType.Type] = configType.Parents
	}
	users, groups, roles := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, record := range all {
		switch {
		case record.Config != nil:
			ref := record.Config.Ref()
			if other, ok := ids[ref.ID]; ok {
				problems = append(problems, fmt.Errorf("%s %s has the ID of another %s", ref.Type, ref.ID, other))
			}
			configs[ref], ids[ref.ID] = true, ref.Type
			for _, alias := range record.Config.Aliases {
				configs[protocol.Ref{Type: ref.Type, ID: alias}] = true
			}
			if _, ok := parents[ref.Type]; !ok {
				problems = append(problems, fmt.Errorf("%s %s is of a type that initialize does not declare", ref.Type, ref.ID))
			}
		case record.User != nil:
			add(users, record.User.Aliases)
		case record.Group != nil:
			add(groups, record.Group.Aliases)
		case record.Role != nil:
			add(roles, record.Role.Aliases)
		}
	}
	known := func(names map[string]bool, alias, kind, of string) {
		if alias != "" && !names[alias] {
			problems = append(problems, fmt.Errorf("%s names the %s %q, which was not sent", of, kind, alias))
		}
	}
	sent := func(ref protocol.Ref, of string) {
		if ref.Scraper == "" && !configs[ref] {
			problems = append(problems, fmt.Errorf("%s names %s %q, which was not sent", of, ref.Type, ref.ID))
		}
	}
	for _, record := range all {
		switch {
		case record.Config != nil:
			for _, parent := range record.Config.Parents {
				if !slices.Contains(parents[record.Config.Type], parent.Type) {
					problems = append(problems, fmt.Errorf("%s %s has a parent of the type %s, which initialize does not declare for it", record.Config.Type, record.Config.ID, parent.Type))
				}
				sent(parent, "a parent of "+record.Config.Type+" "+record.Config.ID)
			}
		case record.Membership != nil:
			known(users, record.Membership.User, "user", "a membership")
			known(groups, record.Membership.Group, "group", "a membership")
		case record.Access != nil:
			of := "the access to " + record.Access.Config.Type + " " + record.Access.Config.ID
			known(users, record.Access.User, "user", of)
			known(groups, record.Access.Group, "group", of)
			known(roles, record.Access.Role, "role", of)
			sent(record.Access.Config, "an access")
		case record.Change != nil:
			sent(record.Change.Config, "a change")
		case record.Analysis != nil:
			sent(record.Analysis.Config, "an analysis")
		}
	}
	return problems
}

func add(names map[string]bool, aliases []string) {
	for _, alias := range aliases {
		names[alias] = true
	}
}

// secrets names a record by its position: what is wrong with it may be a secret
// in any of its fields.
func secrets(credentials map[string]string, all []protocol.Record) []error {
	var problems []error
	for i, record := range all {
		raw, err := json.Marshal(record)
		if err != nil {
			problems = append(problems, err)
			continue
		}
		for key, value := range credentials {
			if encoded, err := json.Marshal(value); err != nil || value != "" && bytes.Contains(raw, bytes.Trim(encoded, `"`)) {
				problems = append(problems, fmt.Errorf("record %d has the credential %s", i, key))
			}
		}
	}
	return problems
}
