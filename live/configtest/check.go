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
	problems = append(problems, records(info, scraped.Records)...)
	problems = append(problems, secrets(options.Credentials, scraped.Records)...)
	return errors.Join(append(problems, registry.Close())...)
}

func unknownKey(ctx context.Context, registry *host.Registry, options Options) error {
	request := protocol.ScrapeRequest{Source: "configtest", Config: json.RawMessage(`{"configtest-unknown":1}`), Credentials: options.Credentials}
	if _, err := registry.Scrape(ctx, options.Binary.Type, request); err == nil {
		return errors.New("scrape: a config with an unknown key is not refused")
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
	for _, record := range all {
		switch {
		case record.Config != nil:
			for _, parent := range record.Config.Parents {
				if !slices.Contains(parents[record.Config.Type], parent.Type) {
					problems = append(problems, fmt.Errorf("%s %s has a parent of the type %s, which initialize does not declare for it", record.Config.Type, record.Config.ID, parent.Type))
				}
				if parent.Scraper == "" && !configs[parent] {
					problems = append(problems, fmt.Errorf("%s %s has the parent %s %s, which was not sent", record.Config.Type, record.Config.ID, parent.Type, parent.ID))
				}
			}
		case record.Membership != nil:
			known(users, record.Membership.User, "user", "a membership")
			known(groups, record.Membership.Group, "group", "a membership")
		case record.Access != nil:
			of := "the access to " + record.Access.Config.Type + " " + record.Access.Config.ID
			known(users, record.Access.User, "user", of)
			known(groups, record.Access.Group, "group", of)
			known(roles, record.Access.Role, "role", of)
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
