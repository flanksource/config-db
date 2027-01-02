package cloudflare

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/flanksource/commons-db/cloud/cloudflare/inventory"

	"github.com/flanksource/config-db/live/protocol"
)

// zoneSettings are those that say how safe a zone's traffic is.
var zoneSettings = []string{"ssl", "min_tls_version", "always_use_https"}

// addressTypes are the DNS records that say where a name is.
var addressTypes = []string{"A", "AAAA", "CNAME"}

func (a *accountScrape) zone(ctx context.Context, zone inventory.Zone) error {
	if a.config.includes(includeZones) {
		if err := a.zoneConfig(ctx, zone); err != nil {
			return err
		}
		if err := a.dnsRecords(ctx, zone); err != nil {
			return err
		}
	}
	if a.config.includes(includePlatform) {
		if err := a.routes(ctx, zone); err != nil {
			return err
		}
	}
	if a.config.includes(includeWAF) {
		return a.rulesets(ctx, zone)
	}
	return nil
}

func (a *accountScrape) zoneConfig(ctx context.Context, zone inventory.Zone) error {
	config := a.newConfig(typeZone, a.id("zone", zone.ID), zone.Name, nil)
	settings := map[string]any{}
	for _, name := range zoneSettings {
		setting, err := a.api.ZoneSetting(ctx, zone.ID, name)
		if err != nil {
			if err := a.failed(fmt.Sprintf("setting %s of %s", name, zone.Name), "Zone Settings Read", includeZones, err); err != nil {
				return err
			}
			continue
		}
		settings[name] = setting.Value
	}
	extra := map[string]any{"settings": settings}
	dnssec, err := a.api.DNSSEC(ctx, zone.ID)
	if err != nil {
		if err := a.failed("DNSSEC of "+zone.Name, "DNS Read", includeZones, err); err != nil {
			return err
		}
	} else {
		extra["dnssec"] = map[string]any{"status": dnssec.Status}
	}
	if config.Config, err = with(zone.Raw, extra); err != nil {
		return err
	}
	config.Aliases, config.CreatedAt = []string{zone.ID}, zone.CreatedOn
	config.Status, config.Health = zoneStatus(zone)
	return a.emit(protocol.Record{Config: &config})
}

func zoneStatus(zone inventory.Zone) (status, health string) {
	switch {
	case zone.Paused:
		return "paused", "warning"
	case zone.Status == "active":
		return zone.Status, "healthy"
	}
	return zone.Status, "unknown"
}

func (a *accountScrape) dnsRecords(ctx context.Context, zone inventory.Zone) error {
	records, err := a.api.DNSRecords(ctx, zone.ID)
	if err != nil {
		return a.failed("DNS records of "+zone.Name, "DNS Read", includeZones, err)
	}
	for _, record := range records {
		config := a.newConfig(typeDNSRecord, a.id("zone", zone.ID)+"/dns/"+record.ID, record.Type+" "+record.Name, record.Raw)
		config.Aliases, config.CreatedAt = []string{record.ID}, record.CreatedOn
		config.Parents = append([]protocol.Ref{{Type: typeZone, ID: a.id("zone", zone.ID)}}, config.Parents...)
		config.Labels = map[string]string{"zone": zone.Name, "type": record.Type}
		if slices.Contains(addressTypes, record.Type) {
			config.Relationships = []protocol.Relationship{{Name: "DNSRecordTarget", Related: a.target(record)}}
		}
		if err := a.emit(protocol.Record{Config: &config}); err != nil {
			return err
		}
	}
	return nil
}

// target is what a record points at: something in the account, or else whatever
// another scraper knows by that address.
func (a *accountScrape) target(record inventory.DNSRecord) protocol.Ref {
	for _, hostname := range []string{record.Content, record.Name} {
		if ref, ok := a.servedBy(hostname); ok {
			return ref
		}
	}
	return protocol.Ref{ID: record.Content, Scraper: protocol.AnyScraper}
}

func (a *accountScrape) rulesets(ctx context.Context, zone inventory.Zone) error {
	rulesets, err := a.api.Rulesets(ctx, zone.ID)
	if err != nil {
		return a.failed("rulesets of "+zone.Name, "Zone WAF Read", includeWAF, err)
	}
	for _, listed := range rulesets {
		// A managed one is Cloudflare's, and the same for everybody. What the zone
		// does with it is in a ruleset of the zone.
		if listed.Kind == "managed" {
			continue
		}
		ruleset, err := a.api.Ruleset(ctx, zone.ID, listed.ID)
		if err != nil {
			if err := a.failed(fmt.Sprintf("ruleset %s of %s", listed.Name, zone.Name), "Zone WAF Read", includeWAF, err); err != nil {
				return err
			}
			continue
		}
		config := a.newConfig(typeRuleset, a.id("zone", zone.ID)+"/ruleset/"+ruleset.ID, zone.Name+" "+ruleset.Phase, ruleset.Raw)
		config.Labels = map[string]string{"zone": zone.Name, "phase": ruleset.Phase, "kind": ruleset.Kind}
		if a.config.includes(includeZones) {
			config.Parents = append([]protocol.Ref{{Type: typeZone, ID: a.id("zone", zone.ID)}}, config.Parents...)
		}
		if err := a.emit(protocol.Record{Config: &config}); err != nil {
			return err
		}
	}
	return nil
}

// with is a document with more keys.
func with(raw json.RawMessage, extra map[string]any) (json.RawMessage, error) {
	document := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &document); err != nil {
		return nil, err
	}
	for key, value := range extra {
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		document[key] = encoded
	}
	return json.Marshal(document)
}
