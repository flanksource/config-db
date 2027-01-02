package cloudflare

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/flanksource/commons-db/cloud/cloudflare/inventory"

	"github.com/flanksource/config-db/live/protocol"
)

// auditOverlap is read again each time, for entries that Cloudflare was late to
// list. config-db stores an entry once.
const auditOverlap = 10 * time.Minute

// cursor is until when the audit log of each account was read.
type cursor map[string]time.Time

func parseCursor(text string) (cursor, error) {
	if text == "" {
		return cursor{}, nil
	}
	c := cursor{}
	if err := json.Unmarshal([]byte(text), &c); err != nil {
		return nil, fmt.Errorf("the cursor is not one of this scraper: %w", err)
	}
	return c, nil
}

func (c cursor) String() string {
	if len(c) == 0 {
		return ""
	}
	text, err := json.Marshal(map[string]time.Time(c))
	if err != nil {
		panic(err) // times and strings always encode
	}
	return string(text)
}

func (a *accountScrape) audit(ctx context.Context) error {
	since, err := a.config.auditSince()
	if err != nil {
		return err
	}
	from := a.now.Add(-since)
	if last, ok := a.cursor[a.account.ID]; ok {
		from = last.Add(-auditOverlap)
	}
	logs, err := a.api.AuditLogs(ctx, a.account.ID, from, a.now)
	if err != nil {
		return a.failed("audit log of "+a.account.Name, "Audit Logs Read", includeAudit, err)
	}
	for _, log := range logs {
		change, err := a.change(log)
		if err != nil {
			return err
		}
		if change.ID == "" || change.CreatedAt.IsZero() {
			a.scrape.mu.Lock()
			a.problems = append(a.problems, protocol.ResourceError{Resource: fmt.Sprintf("audit entry %q of %s", change.ID, a.account.Name), Message: "it needs an ID and a time"})
			a.scrape.mu.Unlock()
			continue
		}
		if err := a.emit(protocol.Record{Change: &change}); err != nil {
			return err
		}
	}
	a.scrape.mu.Lock()
	defer a.scrape.mu.Unlock()
	a.next[a.account.ID] = a.now
	return nil
}

func (a *accountScrape) change(log inventory.AuditLog) (protocol.Change, error) {
	actor := log.Actor.Email
	for _, other := range []string{log.Actor.TokenName, log.Actor.Type, log.Actor.ID} {
		if actor == "" {
			actor = other
		}
	}
	summary := log.Action.Description
	if summary == "" {
		summary = strings.TrimSpace(log.Action.Type + " " + log.Resource.Type)
	}
	severity := "info"
	if log.Action.Result != "" && log.Action.Result != "success" {
		severity, summary = "low", summary+" ("+log.Action.Result+")"
	}
	details, err := auditDetails(log.Raw)
	return protocol.Change{
		Config: a.auditTarget(log), ID: log.ID, Type: changeType(log), Summary: summary, Severity: severity, Source: "Cloudflare",
		CreatedBy: actor, CreatedAt: log.Action.Time, Details: details,
	}, err
}

// auditDetails leaves out what was sent and answered, which can have a secret:
// creating a token answers it.
func auditDetails(raw json.RawMessage) (map[string]any, error) {
	var details map[string]any
	if err := json.Unmarshal(raw, &details); err != nil {
		return nil, err
	}
	if resource, ok := details["resource"].(map[string]any); ok {
		delete(resource, "request")
		delete(resource, "response")
	}
	if request, ok := details["raw"].(map[string]any); ok {
		if uri, ok := request["uri"].(string); ok {
			request["uri"], _, _ = strings.Cut(uri, "?")
		}
	}
	return details, nil
}

// changeType is such as DnsRecordsCreate, of the type of the resource and what
// was done to it.
func changeType(log inventory.AuditLog) string {
	var name strings.Builder
	for _, word := range strings.FieldsFunc(log.Resource.Type+" "+log.Action.Type, func(r rune) bool { return strings.ContainsRune(" _-./", r) }) {
		name.WriteString(strings.ToUpper(word[:1]) + word[1:])
	}
	if name.Len() == 0 {
		return "AuditLog"
	}
	return name.String()
}

// auditTarget is the zone of an entry when that is scraped, and else the account.
// An entry is not put on the very resource: one that it deleted is not scraped.
func (a *accountScrape) auditTarget(log inventory.AuditLog) protocol.Ref {
	if a.config.includes(includeZones) {
		for _, zone := range a.zones {
			if zone.ID == log.Zone.ID {
				return protocol.Ref{Type: typeZone, ID: a.id("zone", zone.ID)}
			}
		}
	}
	return a.accountRef()
}
