package configtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/flanksource/commons-db/plugin"

	"github.com/flanksource/config-db/live/protocol"
)

// Modes of a Fake, each a way for a scrape to go.
const (
	ModeGood = "good"
	// ModePartial fails to read one resource.
	ModePartial = "partial"
	// ModeRateLimited is cut short.
	ModeRateLimited = "rate-limited"
	// ModeUnauthorized has its credential refused.
	ModeUnauthorized = "unauthorized"
	// ModeCrash exits in the middle.
	ModeCrash = "crash"
	// ModeFails cannot scrape at all.
	ModeFails = "fails"
	// ModeHangs goes on until it is cancelled.
	ModeHangs = "hangs"
	// ModeHuge has a config that does not fit in a frame.
	ModeHuge = "huge"
	// ModeMany has more than fits in one.
	ModeMany = "many"
	// ModeMisnamed says it is another scraper.
	ModeMisnamed = "misnamed"
	// ModeEchoes puts its credential in a config.
	ModeEchoes = "echoes"
	// ModeMisplaced does not declare the parents that its configs have.
	ModeMisplaced = "misplaced"
	// ModeLenient does not look at the keys of its config.
	ModeLenient = "lenient"
	// ModeStray has an analysis of a config that it does not send, and a change of
	// one that it names by an alias.
	ModeStray = "stray"
)

// Many is how many configs ModeMany has.
const Many = 3000

// RateLimitedUntil is when ModeRateLimited can go on.
var RateLimitedUntil = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)

// Fake scrapes a server and a database on it, with who can use them.
type Fake struct{ Mode string }

type fakeConfig struct {
	// Environment is the name of the server.
	Environment string `json:"environment"`
}

func (f Fake) Info() protocol.Info {
	info := protocol.Info{Type: "fake", Label: "Fake", Icon: "ghost", Schema: json.RawMessage(`{"type":"object","properties":{"environment":{"type":"string"},"token":{"type":"string"}}}`),
		ConfigTypes: []protocol.ConfigType{{Type: "Fake::Server"}, {Type: "Fake::Database", Parents: []string{"Fake::Server"}}}, Credentials: []string{"token"}}
	switch f.Mode {
	case ModeMisnamed:
		info.Type = "other"
	case ModeMisplaced:
		info.ConfigTypes[1].Parents = nil
	}
	return info
}

func (f Fake) Scrape(ctx context.Context, request protocol.ScrapeRequest, emit protocol.Emit) (protocol.Result, error) {
	config, err := protocol.DecodeConfig[fakeConfig](request)
	if f.Mode == ModeLenient {
		err = json.Unmarshal(request.Config, &config)
	}
	if err != nil {
		return protocol.Result{}, err
	}
	if request.Credentials["token"] == "" {
		return protocol.Result{}, plugin.Refuse(plugin.ReasonAuthRequired, "there is no token")
	}
	if err := emit(f.records(config, request)...); err != nil {
		return protocol.Result{}, err
	}
	result := protocol.Result{Cursor: request.Cursor + "+"}
	switch f.Mode {
	case ModePartial:
		result.Errors = []protocol.ResourceError{{Resource: "backups", Message: "permission denied", Reason: plugin.ReasonDenied}}
	case ModeUnauthorized:
		result.Errors = []protocol.ResourceError{{Resource: "backups", Message: "the token has expired", Reason: plugin.ReasonAuthRequired}}
	case ModeRateLimited:
		result.RateLimitedUntil = &RateLimitedUntil
	case ModeCrash:
		os.Exit(7)
	case ModeFails:
		return protocol.Result{}, errors.New("the server is down")
	case ModeHangs:
		<-ctx.Done()
		return protocol.Result{}, ctx.Err()
	}
	return result, nil
}

func (f Fake) records(config fakeConfig, request protocol.ScrapeRequest) []protocol.Record {
	server := protocol.Config{ID: config.Environment, Type: "Fake::Server", Name: config.Environment, Class: "Server", Status: "Running", Health: "healthy",
		Labels: map[string]string{"cursor": request.Cursor}, Tags: map[string]string{"environment": config.Environment}, Config: json.RawMessage(`{"size":9007199254740993}`)}
	switch f.Mode {
	case ModeHuge:
		server.Config = json.RawMessage(`{"text":"` + strings.Repeat("x", 11<<20) + `"}`)
	case ModeEchoes:
		server.Config = json.RawMessage(`{"token":"` + request.Credentials["token"] + `"}`)
	}
	database := protocol.Config{ID: config.Environment + "/db", Type: "Fake::Database", Name: "db", Aliases: []string{"db." + config.Environment}, Config: json.RawMessage(`{"engine":"fake"}`),
		Parents: []protocol.Ref{server.Ref()}, Relationships: []protocol.Relationship{{Related: server.Ref(), Name: "ServerDatabase"}}}
	records := []protocol.Record{
		{Config: &server},
		{Config: &database},
		{User: &protocol.User{Aliases: []string{"ann@example.com"}, Name: "Ann", Type: "User", Email: "ann@example.com", Tenant: config.Environment}},
		{Group: &protocol.Group{Aliases: []string{"fake:dbas"}, Name: "DBAs", Type: "Group", Tenant: config.Environment}},
		{Role: &protocol.Role{Aliases: []string{"fake:reader"}, Name: "Reader", Type: "Fake", Tenant: config.Environment}},
		{Membership: &protocol.Membership{User: "ann@example.com", Group: "fake:dbas"}},
		{Access: &protocol.Access{Config: database.Ref(), User: "ann@example.com", Role: "fake:reader", Source: "fake-grant"}},
		{Access: &protocol.Access{Config: server.Ref(), Group: "fake:dbas", Role: "fake:reader", Source: "fake-grant"}},
		{Change: &protocol.Change{Config: database.Ref(), ID: "change-1", Type: "Restarted", Summary: "ann restarted it", Severity: "info", Source: "Fake",
			CreatedBy: "ann@example.com", CreatedAt: time.Now().Add(-time.Hour).UTC().Truncate(time.Second), Details: map[string]any{"reason": "upgrade"}}},
		{Analysis: &protocol.Analysis{Config: server.Ref(), ID: "finding-1", Analyzer: "fake", Type: "security", Severity: "high", Summary: "It is open", Status: "open"}},
	}
	if f.Mode == ModeStray {
		for _, record := range records {
			switch {
			case record.Analysis != nil:
				record.Analysis.Config.ID = "gone"
			case record.Change != nil:
				record.Change.Config.ID = database.Aliases[0]
			}
		}
	}
	if f.Mode == ModeMany {
		for i := range Many {
			records = append(records, protocol.Record{Config: &protocol.Config{ID: fmt.Sprint(i), Type: "Fake::Database", Name: fmt.Sprint(i), Config: json.RawMessage(`{"text":"` + strings.Repeat("x", 1000) + `"}`)}})
		}
	}
	return records
}

// serveArgument marks a run of a test binary as the fake plugin.
const serveArgument = "configtest-fake"

// ServeIfFake makes this process the fake plugin, and ends it, when Install's
// script ran it. A test calls it first in its Test function.
func ServeIfFake() {
	if len(os.Args) < 2 || os.Args[len(os.Args)-2] != serveArgument {
		return
	}
	if err := protocol.Serve(context.Background(), Fake{Mode: os.Args[len(os.Args)-1]}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// Install writes config-fake into dir: this test binary, run by the Test function
// named test, in a mode.
func Install(dir, test, mode string) error {
	script := fmt.Sprintf("#!/bin/sh\nexec '%s' -test.run='^%s$' %s %s\n", os.Args[0], test, serveArgument, mode)
	return os.WriteFile(filepath.Join(dir, protocol.Prefix+"fake"), []byte(script), 0o700)
}
