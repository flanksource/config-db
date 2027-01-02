package external

import (
	"bytes"
	gocontext "context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/flanksource/commons-db/connection/plugin"
	dbcontext "github.com/flanksource/commons-db/context"
	dbmodels "github.com/flanksource/commons-db/models"
	dbtypes "github.com/flanksource/commons-db/types"
	dutycontext "github.com/flanksource/duty/context"
	dutytypes "github.com/flanksource/duty/types"

	"github.com/flanksource/config-db/api"
)

// resolver reads credentials. One that is a connection is answered by a
// connection plugin, or else is stored in the database. duty reads every other.
type resolver struct {
	ctx         api.ScrapeContext
	connections dbcontext.Context
	close       func()
}

func newResolver(ctx api.ScrapeContext, connections *plugin.Registry) *resolver {
	// commons-db finds a database in its context under the key that duty uses, and
	// would read duty's connections as its own, deleted ones too. So its context
	// shares nothing with ctx but its end.
	apart, cancel := gocontext.WithCancel(gocontext.Background())
	stop := gocontext.AfterFunc(ctx, cancel)

	attached := connections.Attach(dbcontext.NewContext(apart).WithConnectionResolver(func(_ dbcontext.Context, reference string) (*dbmodels.Connection, error) {
		return storedConnection(ctx.DutyContext(), reference)
	}))
	return &resolver{
		ctx: ctx,
		// An unqualified name is looked up in the scraper's namespace.
		connections: attached.WithConnectionCacheScope("config-db/" + ctx.Namespace()),
		close:       func() { stop(); cancel() },
	}
}

// storedConnection is the connection of a reference with what it refers to, or
// nil when there is none.
func storedConnection(ctx dutycontext.Context, reference string) (*dbmodels.Connection, error) {
	if ctx.DB() == nil {
		return nil, nil
	}
	found, err := dutycontext.FindConnectionByURL(ctx, reference)
	if err != nil || found == nil {
		return nil, err
	}
	hydrated, err := dutycontext.HydrateConnection(ctx, found)
	if err != nil {
		return nil, err
	}
	return &dbmodels.Connection{
		ID: hydrated.ID, Name: hydrated.Name, Namespace: hydrated.Namespace, Source: hydrated.Source, Type: hydrated.Type,
		URL: hydrated.URL, Username: hydrated.Username, Password: hydrated.Password, Properties: dbtypes.JSONStringMap(hydrated.Properties),
		Certificate: hydrated.Certificate, InsecureTLS: hydrated.InsecureTLS, CreatedAt: hydrated.CreatedAt, UpdatedAt: hydrated.UpdatedAt,
	}, nil
}

// resolve is the value of each credential. Its errors name the key, and never
// what is in it.
func (r *resolver) resolve(credentials map[string]json.RawMessage) (map[string]string, error) {
	values := make(map[string]string, len(credentials))
	for _, key := range slices.Sorted(maps.Keys(credentials)) {
		source, err := parseCredential(credentials[key])
		if err != nil {
			return nil, fmt.Errorf("config.%s: %w", key, err)
		}
		if values[key], err = r.value(source); err != nil {
			return nil, fmt.Errorf("config.%s: %w", key, err)
		}
	}
	return values, nil
}

func (r *resolver) value(source dbtypes.EnvVar) (string, error) {
	if reference := connectionOf(source); reference != "" {
		return dbcontext.GetConnectionCredentialFromCache(r.connections, reference)
	}
	raw, err := json.Marshal(source)
	if err != nil {
		return "", err
	}
	var known dutytypes.EnvVar
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&known); err != nil {
		return "", fmt.Errorf("config-db cannot read a credential from %s", source.ValueFrom)
	}
	value, err := r.ctx.GetEnvValueFromCache(known, r.ctx.Namespace())
	if err != nil {
		return "", err
	}
	if value == "" {
		return "", errors.New("the credential is empty")
	}
	return value, nil
}

// invalidate makes the next scrape ask for the credentials that are connections
// again, since what they resolved to was refused.
func (r *resolver) invalidate(credentials map[string]json.RawMessage) error {
	var problems []error
	for _, raw := range credentials {
		source, err := parseCredential(raw)
		if err != nil {
			problems = append(problems, err)
			continue
		}
		if reference := connectionOf(source); reference != "" {
			problems = append(problems, dbcontext.InvalidateConnectionCredential(r.connections, reference))
		}
	}
	return errors.Join(problems...)
}

func connectionOf(source dbtypes.EnvVar) string {
	if source.ValueFrom == nil || source.ValueFrom.Connection == nil {
		return ""
	}
	return *source.ValueFrom.Connection
}

// parseCredential reads an EnvVar, or a string that is one: connection://…,
// secret://…, or the credential itself.
func parseCredential(raw json.RawMessage) (dbtypes.EnvVar, error) {
	var source dbtypes.EnvVar
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return source, source.Scan(text)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&source); err != nil {
		return source, errors.New("it is neither a string nor an EnvVar")
	}
	return source, nil
}
