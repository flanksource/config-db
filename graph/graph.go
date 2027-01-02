// Package graph serves the catalog's hierarchy as Cedar entities, over HTTP and as a JSON-RPC plugin.
// docs/resource-graph.md specifies it.
package graph

import (
	"encoding/json"

	dutyAPI "github.com/flanksource/duty/api"
	"github.com/flanksource/duty/context"
	"github.com/flanksource/duty/query"
)

// Protocol is the version that Info names, and that changes when an older client couldn't read an answer.
const Protocol = "flanksource.graph/v1"

// MaxEntities is how many entities one request can ask for.
const MaxEntities = 100

// EntitiesRequest names configs by their type and name in Cedar.
type EntitiesRequest struct {
	Entities []query.CedarUID `json:"entities"`
}

// EntitiesResponse answers each name in the order asked. An answer without an entity means that nothing has the name.
type EntitiesResponse struct {
	Entities []query.CedarConfig `json:"entities"`
}

// SchemaRequest limits a schema to the types that match a pattern, such as Kubernetes::*, and everything above them.
type SchemaRequest struct {
	Types []string `json:"types,omitempty"`
}

// SchemaResponse is a schema in Cedar's own language.
type SchemaResponse struct {
	Schema string `json:"schema"`
}

func entities(ctx context.Context, request EntitiesRequest) (*EntitiesResponse, error) {
	if len(request.Entities) == 0 || len(request.Entities) > MaxEntities {
		return nil, dutyAPI.Errorf(dutyAPI.EINVALID, "ask for 1 to %d entities, not %d", MaxEntities, len(request.Entities))
	}
	for i, uid := range request.Entities {
		if uid.Type == "" || uid.ID == "" {
			return nil, dutyAPI.Errorf(dutyAPI.EINVALID, "entity %d needs a type and an id", i)
		}
	}
	answers, err := query.CedarEntities(ctx, request.Entities)
	if err != nil {
		return nil, err
	}
	return &EntitiesResponse{Entities: answers}, nil
}

func schema(ctx context.Context, request SchemaRequest) (*SchemaResponse, error) {
	document, err := query.CedarSchema(ctx, request.Types)
	if err != nil {
		return nil, err
	}
	return &SchemaResponse{Schema: document}, nil
}

// decode reads a request, refusing a field it doesn't know: a misspelt "types" would otherwise ask for every type.
func decode[T any](decoder *json.Decoder) (T, error) {
	var request T
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return request, dutyAPI.Errorf(dutyAPI.EINVALID, "read the request: %v", err)
	}
	return request, nil
}
