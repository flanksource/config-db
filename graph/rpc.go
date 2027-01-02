package graph

import (
	"bytes"
	gocontext "context"
	"encoding/json"

	"github.com/flanksource/clicky/jsonrpc"
	"github.com/flanksource/commons-db/plugin"
	"github.com/flanksource/duty/context"
)

// Methods of the plugin, besides initialize, which answers Info.
const (
	MethodEntities = "graph/entities"
	MethodSchema   = "graph/schema"
)

// Info is what the plugin says of itself.
type Info struct {
	Protocol string `json:"protocol"`
	Version  string `json:"version,omitempty"`
}

// Serve answers a host on this process's stdin and stdout until stdin closes.
func Serve(ctx context.Context, version string) error {
	return plugin.Serve(ctx, func(plugin.Notify) jsonrpc.Handler { return NewHandler(ctx, version) })
}

// NewHandler answers the plugin's methods.
func NewHandler(ctx context.Context, version string) jsonrpc.Handler {
	return func(request gocontext.Context, method string, params json.RawMessage) (any, error) {
		result, err := handle(ctx.Wrap(request), version, method, params)
		return result, plugin.ToRPC(err)
	}
}

func handle(ctx context.Context, version, method string, params json.RawMessage) (any, error) {
	switch method {
	case plugin.MethodInitialize:
		return Info{Protocol: Protocol, Version: version}, nil
	case MethodEntities:
		request, err := decode[EntitiesRequest](json.NewDecoder(bytes.NewReader(params)))
		if err != nil {
			return nil, jsonrpc.InvalidParams(err)
		}
		return entities(ctx, request)
	case MethodSchema:
		request, err := decode[SchemaRequest](json.NewDecoder(bytes.NewReader(params)))
		if err != nil {
			return nil, jsonrpc.InvalidParams(err)
		}
		return schema(ctx, request)
	}
	return nil, jsonrpc.MethodNotFound(method)
}
