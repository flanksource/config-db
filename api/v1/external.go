package v1

import (
	"encoding/json"

	"github.com/invopop/jsonschema"
)

// External scrapes with an executable named config-<scraper>, found in
// CONFIG_PLUGINS_DIR or on $PATH.
type External struct {
	BaseScraper `yaml:",inline" json:",inline"`

	// Scraper names the executable, without its config- prefix. Example: cloudflare
	Scraper string `yaml:"scraper" json:"scraper"`

	// Config is the scraper's own configuration, which it checks itself. A key
	// that holds a credential takes an EnvVar, or a string such as
	// connection://cloudflare/prod, which a connection plugin can answer.
	//
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Type=object
	Config json.RawMessage `yaml:"config,omitempty" json:"config,omitempty"`
}

// JSONSchemaExtend makes config an object: a json.RawMessage is anything.
func (External) JSONSchemaExtend(schema *jsonschema.Schema) {
	if config, ok := schema.Properties.Get("config"); ok {
		schema.Properties.Set("config", &jsonschema.Schema{Type: "object", Description: config.Description})
	}
}
