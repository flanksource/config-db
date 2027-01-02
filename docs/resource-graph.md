# Resource graph

config-db knows what contains what: a Deployment belongs to a HelmRelease, a Worker to an account, a workflow to a repository. The resource graph gives that hierarchy to [Cedar](https://docs.cedarpolicy.com), so that a policy can grant access on a container and cover everything in it, as [Cedar recommends](https://docs.cedarpolicy.com/bestpractices/bp-resources-containers.html).

```cedar
// Everything the shop release deploys, now and later.
permit (
  principal,
  action in Action::"write",
  resource in Kubernetes::HelmRelease::"prod/shop/shop"
);
```

The graph says what things are and where they are. It never says who may do what: every permit is in the policy.

## Entities

| Cedar | From |
|---|---|
| type, such as `Kubernetes::Deployment` | `config_items.type` |
| ID, such as `prod/shop/web` | the config's name, after the tags that say where it is |
| parents | every config in `config_items.path`, and the Scopes the config is in |
| attribute `name` | `config_items.name` |
| Cedar tags | `config_items.tags` |

```json
{
  "uid": { "type": "Kubernetes::Deployment", "id": "prod/shop/web" },
  "attrs": { "name": "web" },
  "parents": [
    { "type": "Kubernetes::Cluster", "id": "prod" },
    { "type": "Kubernetes::HelmRelease", "id": "prod/shop/shop" },
    { "type": "Kubernetes::Namespace", "id": "prod/shop" },
    { "type": "RBAC::Scope", "id": "default/shop" }
  ],
  "tags": { "cluster": "prod", "namespace": "shop" }
}
```

- The parents are all ancestors, not only the nearest, so one entity is enough for Cedar's `in`.
- Scopes are not inherited, as in Mission Control. A config below something that is in a Scope isn't in it.
- The config itself is never served, so a secret in it stays in config-db.
- Only configs that a scraper made are served. Anybody who may edit the catalog can add others.

### Names

A config's own name isn't unique, so it follows where the config is.

| Provider | ID | Example |
|---|---|---|
| Kubernetes, Crossplane, Mission Control | cluster / namespace / name | `prod/shop/web` |
| Cloudflare | account / name | `acme/shop` |
| AWS | account / region / name | `123456789012/eu-west-1/orders` |
| GCP | project / region / name | `acme-prod/europe-west1/orders` |
| Azure | subscription / resource group / name | `production/shop/orders` |
| GitHub repository | owner / name - first six digits of its ID | `acme/shop-123456` |
| GitHub Actions workflow | organization / repository / name | `acme/shop/Deploy` |
| Scope | namespace / name | `default/shop` |
| Any other | name | |

- A part whose tag is missing is left out. A cluster, namespace or account doesn't repeat itself.
- **Two live configs of one type with one name are refused**, and so is everything below either of them. Otherwise the second would share the permits of the first.
- A config that is deleted and made again under its name keeps its access. Whoever can do that already controls the place it's in.
- A GitHub repository's name can be taken over by somebody else, so its ID follows. The digits must be right as well as the name.

## Containers

| To grant on | Use |
|---|---|
| All that a HelmRelease or Kustomization deploys | `resource in Kubernetes::HelmRelease::"prod/shop/shop"` |
| A whole cluster or account | `resource in Kubernetes::Cluster::"prod"` |
| One type in a container | `resource is Kubernetes::Deployment in Kubernetes::HelmRelease::"prod/shop/shop"` |
| A namespace | `resource in RBAC::Scope::"default/prod-shop"`, a Scope that selects it |
| Things with nothing in common above them | `resource in RBAC::Scope::"default/shop"`, a Scope that selects their names |

**Don't grant on a `Kubernetes::Namespace`.** A config has one path. What Helm deployed is under its release, and the release is under whatever deployed it, or the namespace that its own object is in. So the namespace `shop` lacks what Helm deployed to it, and `flux-system` can hold every app whose release is there.

**Whoever can put something into a container gives its users access to it.** Flux finds its own by labels, and a Scope can select by tags and labels. For permits, prefer Scopes that select exact names, and keep them in Git.

## Schema

The Cedar schema of the entities is made from the types in the catalog.

```
namespace AWS {
  @configType("AWS::::Account")
  entity Account in [RBAC::Scope] = { name: String } tags String;
}
namespace Kubernetes {
  entity Cluster in [RBAC::Scope] = { name: String } tags String;
  entity HelmRelease in [Kubernetes::Cluster, Kubernetes::Namespace, RBAC::Scope] = { name: String } tags String;
  entity Namespace in [Kubernetes::Cluster, RBAC::Scope] = { name: String } tags String;
}
namespace RBAC {
  entity Scope;
}
```

- A type's parents are the types that configs of it have been found under.
- Empty parts of a type are dropped, other characters that Cedar doesn't accept become `_`, and a word that Cedar reserves gets a `_` after it. `@configType` keeps the original. Two types that would become one are refused.
- A type without a provider is in the namespace `Config`. Cedar refuses a type without a namespace that has the name of another with one.
- `RBAC::Scope` is a Mission Control Scope. `MissionControl::Scope` is the config of a Scope resource that was scraped from a cluster.

Keep the schema beside the policy in Git and refresh it when types are added. Checking a policy then doesn't depend on config-db, and a change to what a policy can say is reviewed.

## Serving

| | HTTP | JSON-RPC |
|---|---|---|
| Entities | `POST /graph/v1/entities` | `graph/entities` |
| Schema | `GET /graph/v1/schema?types=Kubernetes::*,AWS::Account` | `graph/schema` |

```json
{ "entities": [{ "type": "Kubernetes::Deployment", "id": "prod/shop/web" }] }
```

```json
{
  "entities": [
    {
      "uid": { "type": "Kubernetes::Deployment", "id": "prod/shop/web" },
      "entity": {},
      "revision": "5f1d0c9b7a3e4f21",
      "scraped_at": "2027-01-02T12:00:00Z"
    }
  ]
}
```

- `entity` is `null` when nothing has the name. That is an answer, not an error.
- `revision` changes when the entity does.
- One request asks for up to 100 entities. An unknown field is an error.
- The schema covers the types asked for and everything above them. Without `types` it covers all.

**HTTP.** config-db has no sign-in of its own and must not be exposed. Mission Control forwards `/config/graph` to it for callers that may read the catalog.

**JSON-RPC.** `config-db graph serve` answers on stdin and stdout until stdin closes, and reads the database that `DB_URL` names.

## What a reader of the graph must do

- **Refuse a request when the graph can't be read.** Cedar skips a `forbid` that fails to evaluate, so deciding without the graph could allow what it forbids.
- Treat an entity as current for about a minute, and decide how long an older one may be used while config-db can't be reached. Until then, something that left a container still has the access.
- Take callers from a verified token, never from the graph.
