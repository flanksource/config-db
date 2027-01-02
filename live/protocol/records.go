package protocol

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Record is one thing that was scraped: exactly one of its fields is set.
type Record struct {
	Config     *Config     `json:"config,omitempty"`
	Change     *Change     `json:"change,omitempty"`
	User       *User       `json:"user,omitempty"`
	Group      *Group      `json:"group,omitempty"`
	Role       *Role       `json:"role,omitempty"`
	Membership *Membership `json:"membership,omitempty"`
	Access     *Access     `json:"access,omitempty"`
	Analysis   *Analysis   `json:"analysis,omitempty"`
}

// AnyScraper in a Ref finds a config whichever scraper has it.
const AnyScraper = "all"

// Ref names a config by its own ID, or by one of its aliases.
type Ref struct {
	// Type can be empty only with AnyScraper.
	Type string `json:"type,omitempty"`
	ID   string `json:"id"`
	// Scraper is empty for a config of this scrape, or AnyScraper.
	Scraper string `json:"scraper,omitempty"`
}

func (r Ref) validate() error {
	if r.ID == "" || r.Type == "" && r.Scraper != AnyScraper {
		return fmt.Errorf("%q of type %q does not name a config", r.ID, r.Type)
	}
	return nil
}

type Config struct {
	// ID is that of the config where it is from. config-db makes its own from this
	// alone, so it must not be that of a config of another Type, nor of one from
	// elsewhere: a URI is best.
	ID          string            `json:"id"`
	Type        string            `json:"type"`
	Name        string            `json:"name"`
	Class       string            `json:"class,omitempty"`
	Description string            `json:"description,omitempty"`
	Status      string            `json:"status,omitempty"`
	Health      string            `json:"health,omitempty"`
	Aliases     []string          `json:"aliases,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Tags        map[string]string `json:"tags,omitempty"`
	CreatedAt   *time.Time        `json:"createdAt,omitempty"`
	// Config is the whole document, a JSON object. It must not hold a secret.
	Config json.RawMessage `json:"config"`
	// Parents are the configs that this one can be beneath, the best first.
	Parents       []Ref          `json:"parents,omitempty"`
	Relationships []Relationship `json:"relationships,omitempty"`
}

func (c Config) Ref() Ref { return Ref{Type: c.Type, ID: c.ID} }

// Relationship is from the config that has it to another.
type Relationship struct {
	Related Ref `json:"related"`
	// Name says what the relationship is, such as WorkerKVNamespace.
	Name string `json:"name"`
}

// Change is something that happened to a config.
type Change struct {
	Config Ref `json:"config"`
	// ID is that of the change where it is from. The host stores one ID once.
	ID        string         `json:"id"`
	Type      string         `json:"type"`
	Summary   string         `json:"summary,omitempty"`
	Severity  string         `json:"severity,omitempty"`
	Source    string         `json:"source,omitempty"`
	CreatedBy string         `json:"createdBy,omitempty"`
	CreatedAt time.Time      `json:"createdAt"`
	Details   map[string]any `json:"details,omitempty"`
}

// User is somebody, or something, that can have access. Aliases name it in an
// Access or a Membership, and are shared with what other scrapers say of it.
type User struct {
	Aliases   []string   `json:"aliases"`
	Name      string     `json:"name"`
	Type      string     `json:"type"`
	Email     string     `json:"email,omitempty"`
	Tenant    string     `json:"tenant,omitempty"`
	CreatedAt *time.Time `json:"createdAt,omitempty"`
}

type Group struct {
	Aliases []string `json:"aliases"`
	Name    string   `json:"name"`
	Type    string   `json:"type"`
	Tenant  string   `json:"tenant,omitempty"`
}

type Role struct {
	Aliases     []string `json:"aliases"`
	Name        string   `json:"name"`
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Tenant      string   `json:"tenant,omitempty"`
}

// Membership puts a user in a group, each by an alias.
type Membership struct {
	User  string `json:"user"`
	Group string `json:"group"`
}

// Access lets a user or a group do what a role can to a config, each by an alias.
type Access struct {
	Config Ref    `json:"config"`
	User   string `json:"user,omitempty"`
	Group  string `json:"group,omitempty"`
	Role   string `json:"role"`
	// Source says what gives the access, such as the name of a policy.
	Source string `json:"source,omitempty"`
}

// Analysis is a finding about a config.
type Analysis struct {
	Config Ref `json:"config"`
	// ID is that of the finding, and is the same each time it is found.
	ID       string         `json:"id"`
	Analyzer string         `json:"analyzer"`
	Type     string         `json:"type"`
	Severity string         `json:"severity"`
	Summary  string         `json:"summary"`
	Messages []string       `json:"messages,omitempty"`
	Status   string         `json:"status,omitempty"`
	Details  map[string]any `json:"details,omitempty"`
}

// Validate is what is wrong with the record.
func (r Record) Validate() error {
	var problems []error
	kinds := 0
	check := func(set bool, kind string, problem func() error) {
		if !set {
			return
		}
		kinds++
		if err := problem(); err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", kind, err))
		}
	}
	check(r.Config != nil, "config", func() error { return r.Config.validate() })
	check(r.Change != nil, "change", func() error { return r.Change.validate() })
	check(r.User != nil, "user", func() error { return named(r.User.Name, r.User.Aliases) })
	check(r.Group != nil, "group", func() error { return named(r.Group.Name, r.Group.Aliases) })
	check(r.Role != nil, "role", func() error { return named(r.Role.Name, r.Role.Aliases) })
	check(r.Membership != nil, "membership", func() error {
		if r.Membership.User == "" || r.Membership.Group == "" {
			return errors.New("it needs a user and a group")
		}
		return nil
	})
	check(r.Access != nil, "access", func() error { return r.Access.validate() })
	check(r.Analysis != nil, "analysis", func() error { return r.Analysis.validate() })
	if kinds != 1 {
		problems = append(problems, fmt.Errorf("a record is one thing, and this is %d", kinds))
	}
	return errors.Join(problems...)
}

func named(name string, aliases []string) error {
	if name == "" || len(aliases) == 0 {
		return fmt.Errorf("%q needs a name and an alias", name)
	}
	return nil
}

func (c Config) validate() error {
	if c.Name == "" || c.Type == "" {
		return fmt.Errorf("%q of type %q needs a name and a type", c.ID, c.Type)
	}
	if err := c.Ref().validate(); err != nil {
		return err
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(c.Config, &document); err != nil || document == nil {
		return fmt.Errorf("the document of %s %s is not a JSON object", c.Type, c.ID)
	}
	for _, parent := range c.Parents {
		if err := parent.validate(); err != nil {
			return fmt.Errorf("a parent of %s %s: %w", c.Type, c.ID, err)
		}
	}
	for _, relationship := range c.Relationships {
		if err := relationship.Related.validate(); err != nil {
			return fmt.Errorf("a relationship of %s %s: %w", c.Type, c.ID, err)
		}
	}
	return nil
}

func (c Change) validate() error {
	if c.ID == "" || c.Type == "" || c.CreatedAt.IsZero() {
		return fmt.Errorf("%q needs an ID, a type and a time", c.ID)
	}
	return c.Config.validate()
}

func (a Access) validate() error {
	if (a.User == "") == (a.Group == "") {
		return fmt.Errorf("that to %s %s needs either a user or a group", a.Config.Type, a.Config.ID)
	}
	if a.Role == "" {
		return fmt.Errorf("that to %s %s needs a role", a.Config.Type, a.Config.ID)
	}
	return a.Config.validate()
}

func (a Analysis) validate() error {
	if a.ID == "" || a.Analyzer == "" || a.Summary == "" {
		return fmt.Errorf("%q needs an ID, an analyzer and a summary", a.ID)
	}
	return a.Config.validate()
}
