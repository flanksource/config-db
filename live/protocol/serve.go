package protocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/flanksource/clicky/jsonrpc"

	"github.com/flanksource/commons-db/plugin"
)

const (
	// batchBytes is how much is sent at a time.
	batchBytes = 1 << 20
	// maxRecordBytes leaves room for the rest of a frame.
	maxRecordBytes = jsonrpc.MaxFrameBytes - batchBytes
)

// Emit sends records to the host. It can be used by several goroutines at once.
type Emit func(records ...Record) error

// Scraper is what a program scrapes with.
type Scraper interface {
	// Info describes the scraper; Serve fills in Protocol.
	Info() Info
	// Scrape emits all that the request asks for. What could not be read goes in
	// the Result's Errors; an error is for a scrape that could not be done at all.
	Scrape(ctx context.Context, request ScrapeRequest, emit Emit) (Result, error)
}

// Serve answers a host on this process's stdin and stdout until stdin closes.
// See plugin.Serve for what becomes of os.Stdout.
func Serve(ctx context.Context, scraper Scraper) error {
	if err := scraper.Info().Validate(); err != nil {
		return err
	}
	return plugin.Serve(ctx, func(notify plugin.Notify) jsonrpc.Handler {
		return func(ctx context.Context, method string, params json.RawMessage) (any, error) {
			result, err := handle(ctx, scraper, notify, method, params)
			return result, plugin.ToRPC(err)
		}
	})
}

func handle(ctx context.Context, scraper Scraper, notify plugin.Notify, method string, params json.RawMessage) (any, error) {
	switch method {
	case plugin.MethodInitialize:
		info := scraper.Info()
		info.Protocol = Protocol
		return info, nil
	case MethodScrape:
		return plugin.With(params, func(request ScrapeRequest) (any, error) {
			response, err := scrape(ctx, scraper, notify, request)
			if completedErr := notify(plugin.NotifyCompleted, request.RunID); completedErr != nil {
				return nil, errors.Join(err, completedErr)
			}
			return response, err
		})
	}
	return nil, jsonrpc.MethodNotFound(method)
}

func scrape(ctx context.Context, scraper Scraper, notify plugin.Notify, request ScrapeRequest) (ScrapeResponse, error) {
	b := &batcher{runID: request.RunID, notify: notify}
	result, err := scraper.Scrape(ctx, request, func(records ...Record) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return b.add(records)
	})
	if err != nil {
		return ScrapeResponse{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.flush(); err != nil {
		return ScrapeResponse{}, err
	}
	return ScrapeResponse{Result: result, Records: b.sent}, nil
}

// batcher sends records a few at a time, each frame well under the limit.
type batcher struct {
	runID  string
	notify plugin.Notify

	mu      sync.Mutex
	pending []json.RawMessage
	size    int
	sent    int
}

func (b *batcher) add(records []Record) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, record := range records {
		if err := record.Validate(); err != nil {
			return fmt.Errorf("a record is wrong: %w", err)
		}
		raw, err := json.Marshal(record)
		if err != nil {
			return fmt.Errorf("encode a record: %w", err)
		}
		if len(raw) > maxRecordBytes {
			return fmt.Errorf("%s is %d bytes, more than the %d that can be sent", record.describe(), len(raw), maxRecordBytes)
		}
		if b.size > 0 && b.size+len(raw) > batchBytes {
			if err := b.flush(); err != nil {
				return err
			}
		}
		b.pending, b.size = append(b.pending, raw), b.size+len(raw)
	}
	return nil
}

func (b *batcher) flush() error {
	if len(b.pending) == 0 {
		return nil
	}
	batch := struct {
		RunID   string            `json:"runId"`
		Records []json.RawMessage `json:"records"`
	}{b.runID, b.pending}
	if err := b.notify(NotifyRecords, batch); err != nil {
		return err
	}
	b.sent += len(b.pending)
	b.pending, b.size = nil, 0
	return nil
}

func (r Record) describe() string {
	switch {
	case r.Config != nil:
		return r.Config.Type + " " + r.Config.ID
	case r.Change != nil:
		return "change " + r.Change.ID
	case r.Analysis != nil:
		return "analysis " + r.Analysis.ID
	}
	return "a record"
}
