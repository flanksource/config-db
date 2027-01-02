package cloudflare

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/flanksource/commons-db/cloud/cloudflare/inventory"

	"github.com/flanksource/config-db/live/protocol"
)

// hidden is stored in place of the value of a variable. Anybody who can read the
// Worker can read it, and people put secrets there all the same.
const hidden = "(hidden)"

func (a *accountScrape) workers(ctx context.Context) error {
	workers, err := a.api.Workers(ctx, a.account.ID)
	if err != nil {
		return a.failed("Workers of "+a.account.Name, "Workers Scripts Read", includePlatform, err)
	}
	configs := make(map[string]*protocol.Config, len(workers))
	for _, worker := range workers {
		config := a.newConfig(typeWorker, a.id("worker", worker.Name), worker.Name, worker.Raw)
		config.Aliases, config.CreatedAt = []string{worker.ID}, worker.CreatedOn
		settings, err := a.api.WorkerSettings(ctx, a.account.ID, worker.Name)
		if err != nil {
			if err := a.failed("settings of the Worker "+worker.Name, "Workers Scripts Read", includePlatform, err); err != nil {
				return err
			}
		} else {
			redacted, err := redactBindings(settings.Raw)
			if err != nil {
				return err
			}
			if config.Config, err = with(worker.Raw, map[string]any{"settings": redacted}); err != nil {
				return err
			}
			config.Relationships = a.bindings(settings.Bindings)
		}
		configs[worker.Name] = &config
	}
	a.mu.Lock()
	a.workerConfigs = configs
	a.mu.Unlock()

	domains, err := a.api.WorkerDomains(ctx, a.account.ID)
	if err != nil {
		return a.failed("Worker domains of "+a.account.Name, "Workers Scripts Read", includePlatform, err)
	}
	for _, domain := range domains {
		if configs[domain.Worker] != nil {
			a.serves(domain.Hostname, configs[domain.Worker].Ref())
		}
	}
	return nil
}

// sendWorkers sends the Workers with all that relates to them.
func (a *accountScrape) sendWorkers() error {
	for _, name := range slices.Sorted(maps.Keys(a.workerConfigs)) {
		if err := a.emit(protocol.Record{Config: a.workerConfigs[name]}); err != nil {
			return err
		}
	}
	return nil
}

func (a *accountScrape) bindings(bindings []inventory.Binding) []protocol.Relationship {
	var relationships []protocol.Relationship
	add := func(name, typ, kind, of string) {
		if of == "" {
			return
		}
		relationship := protocol.Relationship{Name: name, Related: protocol.Ref{Type: typ, ID: a.id(kind, of)}}
		if !slices.Contains(relationships, relationship) {
			relationships = append(relationships, relationship)
		}
	}
	for _, binding := range bindings {
		switch binding.Type {
		case "kv_namespace":
			add("WorkerKVNamespace", typeKV, "kv", binding.NamespaceID)
		case "r2_bucket":
			add("WorkerR2Bucket", typeR2, "r2", binding.BucketName)
		case "d1":
			add("WorkerD1Database", typeD1, "d1", binding.DatabaseID)
		case "queue":
			// A queue is bound by its name, and is an alias of its config by it.
			add("WorkerQueue", typeQueue, "queue-name", binding.QueueName)
		case "service":
			add("WorkerService", typeWorker, "worker", binding.Service)
		}
	}
	return relationships
}

func (a *accountScrape) routes(ctx context.Context, zone inventory.Zone) error {
	routes, err := a.api.WorkerRoutes(ctx, zone.ID)
	if err != nil {
		return a.failed("Worker routes of "+zone.Name, "Workers Routes Read", includePlatform, err)
	}
	if !a.config.includes(includeZones) {
		return nil // there is no zone to relate to
	}
	seen := map[string]bool{}
	for _, route := range routes {
		if route.Script == "" || seen[route.Script] {
			continue
		}
		seen[route.Script] = true
		a.relate(route.Script, protocol.Relationship{Name: "WorkerRouteZone", Related: protocol.Ref{Type: typeZone, ID: a.id("zone", zone.ID)}})
	}
	return nil
}

func (a *accountScrape) pages(ctx context.Context) error {
	projects, err := a.api.PagesProjects(ctx, a.account.ID)
	if err != nil {
		return a.failed("Pages projects of "+a.account.Name, "Pages Read", includePlatform, err)
	}
	for _, project := range projects {
		raw, err := redactVariables(project.Raw)
		if err != nil {
			return err
		}
		config := a.newConfig(typePages, a.id("pages", project.Name), project.Name, raw)
		config.Aliases, config.CreatedAt = []string{project.ID}, project.CreatedOn
		for _, hostname := range append([]string{project.Subdomain}, project.Domains...) {
			a.serves(hostname, config.Ref())
		}
		if err := a.emit(protocol.Record{Config: &config}); err != nil {
			return err
		}
	}
	return nil
}

// stored is a config of something that holds data.
func (a *accountScrape) stored(typ, kind, of, name string, raw json.RawMessage, created *time.Time, aliases ...string) error {
	config := a.newConfig(typ, a.id(kind, of), name, raw)
	config.CreatedAt, config.Aliases = created, aliases
	return a.emit(protocol.Record{Config: &config})
}

func (a *accountScrape) buckets(ctx context.Context) error {
	buckets, err := a.api.R2Buckets(ctx, a.account.ID)
	if err != nil {
		return a.failed("R2 buckets of "+a.account.Name, "Workers R2 Storage Read", includePlatform, err)
	}
	for _, bucket := range buckets {
		if err := a.stored(typeR2, "r2", bucket.Name, bucket.Name, bucket.Raw, bucket.CreationDate); err != nil {
			return err
		}
	}
	return nil
}

func (a *accountScrape) namespaces(ctx context.Context) error {
	namespaces, err := a.api.KVNamespaces(ctx, a.account.ID)
	if err != nil {
		return a.failed("KV namespaces of "+a.account.Name, "Workers KV Storage Read", includePlatform, err)
	}
	for _, namespace := range namespaces {
		if err := a.stored(typeKV, "kv", namespace.ID, namespace.Title, namespace.Raw, nil, namespace.ID); err != nil {
			return err
		}
	}
	return nil
}

func (a *accountScrape) databases(ctx context.Context) error {
	databases, err := a.api.D1Databases(ctx, a.account.ID)
	if err != nil {
		return a.failed("D1 databases of "+a.account.Name, "D1 Read", includePlatform, err)
	}
	for _, database := range databases {
		if err := a.stored(typeD1, "d1", database.ID, database.Name, database.Raw, database.CreatedAt, database.ID); err != nil {
			return err
		}
	}
	return nil
}

func (a *accountScrape) queues(ctx context.Context) error {
	queues, err := a.api.Queues(ctx, a.account.ID)
	if err != nil {
		return a.failed("queues of "+a.account.Name, "Queues Read", includePlatform, err)
	}
	for _, queue := range queues {
		if err := a.stored(typeQueue, "queue", queue.ID, queue.Name, queue.Raw, queue.CreatedOn, queue.ID, a.id("queue-name", queue.Name)); err != nil {
			return err
		}
	}
	return nil
}

// redactBindings is a Worker's settings without the values of its variables.
func redactBindings(raw json.RawMessage) (map[string]any, error) {
	var settings map[string]any
	if err := json.Unmarshal(raw, &settings); err != nil {
		return nil, err
	}
	bindings, _ := settings["bindings"].([]any)
	for _, item := range bindings {
		binding, _ := item.(map[string]any)
		// text is that of a variable or a secret, and json that of a variable that is not text.
		for _, key := range []string{"text", "json", "key_base64", "key_jwk"} {
			if _, ok := binding[key]; ok {
				binding[key] = hidden
			}
		}
	}
	return settings, nil
}

// redactVariables is a Pages project without the values of its variables,
// wherever they are: a deployment has those it was made with.
func redactVariables(raw json.RawMessage) (json.RawMessage, error) {
	var project any
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	if err := decoder.Decode(&project); err != nil {
		return nil, err
	}
	hideVariables(project)
	return json.Marshal(project)
}

func hideVariables(value any) {
	switch value := value.(type) {
	case []any:
		for _, item := range value {
			hideVariables(item)
		}
	case map[string]any:
		for key, item := range value {
			variables, ok := item.(map[string]any)
			if key != "env_vars" || !ok {
				hideVariables(item)
				continue
			}
			for _, variable := range variables {
				if variable, ok := variable.(map[string]any); ok {
					variable["value"] = hidden
				}
			}
		}
	}
}
