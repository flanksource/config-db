// Package protocol lets an executable be a scraper. One named config-<type>,
// found in CONFIG_PLUGINS_DIR or on $PATH, scrapes by speaking
// flanksource.config/v1 (see commons-db's package plugin for the transport).
//
// A program serves the protocol by passing a Scraper to Serve. Package host runs
// such programs. Neither depends on the rest of config-db.
package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/flanksource/commons-db/plugin"
)

// Protocol is the version this package speaks.
const Protocol = "flanksource.config/v1"

// MethodScrape reads everything that a config asks for: ScrapeRequest →
// ScrapeResponse, after the records were sent with NotifyRecords.
const MethodScrape = "config/scrape"

// NotifyRecords gives the host some of a scrape's records: Batch.
const NotifyRecords = "config/records"

// DirVariable lists the directories searched before $PATH.
const DirVariable = "CONFIG_PLUGINS_DIR"

// Prefix comes before the type in an executable's name.
const Prefix = "config-"

// Family is the config-<type> executables.
func Family() plugin.Family {
	return plugin.Family{Prefix: Prefix, DirVariable: DirVariable}
}

// Info is what a plugin says of the scraper it adds.
type Info struct {
	Protocol string `json:"protocol"`
	// Version is the plugin's own.
	Version string `json:"version,omitempty"`
	Type    string `json:"type"`
	Label   string `json:"label,omitempty"`
	Icon    string `json:"icon,omitempty"`
	// Schema is the JSON schema of the scraper's config.
	Schema json.RawMessage `json:"schema"`
	// ConfigTypes are the types of the configs it scrapes.
	ConfigTypes []ConfigType `json:"configTypes"`
	// Credentials are the keys of the config that hold a credential. The host
	// takes them out of the config, and sends what they resolve to beside it.
	Credentials []string `json:"credentials,omitempty"`
}

// ConfigType is a type of config that a scraper has.
type ConfigType struct {
	Type string `json:"type"`
	// Parents are the types that a config's parents can be of, the best first. A
	// root has none.
	Parents []string `json:"parents,omitempty"`
}

// Validate is what is wrong with the declaration.
func (i Info) Validate() error {
	var schema map[string]any
	if err := json.Unmarshal(i.Schema, &schema); err != nil {
		return fmt.Errorf("scraper %s: its schema is not a JSON object: %w", i.Type, err)
	}
	if schema == nil {
		return fmt.Errorf("scraper %s: its schema is null, not a JSON object", i.Type)
	}
	if len(i.ConfigTypes) == 0 {
		return fmt.Errorf("scraper %s: it declares no config types", i.Type)
	}
	declared := map[string]bool{}
	for _, configType := range i.ConfigTypes {
		if configType.Type == "" || slices.Contains(configType.Parents, "") {
			return fmt.Errorf("scraper %s: it declares a config type, or a parent of one, without a name", i.Type)
		}
		if declared[configType.Type] {
			return fmt.Errorf("scraper %s: it declares the config type %s twice", i.Type, configType.Type)
		}
		declared[configType.Type] = true
	}
	return nil
}

type ScrapeRequest struct {
	// RunID is the host's own for this scrape; each batch repeats it.
	RunID string `json:"runId"`
	// Source names the scrape, for messages.
	Source string          `json:"source"`
	Config json.RawMessage `json:"config"`
	// Credentials are the values of the keys that Info.Credentials names.
	Credentials map[string]string `json:"credentials,omitempty"`
	// Cursor is that of the last scrape, when the host still knows it.
	Cursor string `json:"cursor,omitempty"`
}

func (r ScrapeRequest) CompletionID() string { return r.RunID }

// Unbounded keeps the scrape going past the client's request timeout.
func (ScrapeRequest) Unbounded() bool { return true }

// DecodeConfig reads the config as a T, refusing a key that T does not have.
func DecodeConfig[T any](request ScrapeRequest) (T, error) {
	var config T
	decoder := json.NewDecoder(bytes.NewReader(request.Config))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil && !errors.Is(err, io.EOF) {
		return config, fmt.Errorf("the config of %s is wrong: %w", request.Source, err)
	}
	return config, nil
}

// Result is how a scrape ended.
type Result struct {
	// Cursor is given to the next scrape.
	Cursor string `json:"cursor,omitempty"`
	// Errors are what could not be read. The host keeps what it has of a scraper
	// that had any, since it cannot tell what is gone from what was not read.
	Errors []ResourceError `json:"errors,omitempty"`
	// RateLimitedUntil is when to scrape again, for a scrape that was cut short.
	RateLimitedUntil *time.Time `json:"rateLimitedUntil,omitempty"`
}

type ScrapeResponse struct {
	Result
	// Records is how many were sent.
	Records int `json:"records"`
}

// ResourceError is why some of the resources could not be read.
type ResourceError struct {
	// Resource is what could not be read, such as "DNS records of example.com".
	Resource string `json:"resource"`
	Message  string `json:"message"`
	// Reason is plugin.ReasonAuthRequired when the credential was not accepted,
	// for the host to get another one.
	Reason plugin.Reason `json:"reason,omitempty"`
}

func (e ResourceError) Error() string { return e.Resource + ": " + e.Message }

type Batch struct {
	RunID   string   `json:"runId"`
	Records []Record `json:"records"`
}
