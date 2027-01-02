package cloudflare

import (
	"context"
	"slices"
	"strings"

	"github.com/flanksource/commons-db/cloud/cloudflare/inventory"

	"github.com/flanksource/config-db/live/protocol"
)

const (
	sourceMember = "cloudflare-member"
	sourceToken  = "cloudflare-api-token"
	sourcePolicy = "cloudflare-access-policy"

	allow = "allow"

	resourceAccount = "com.cloudflare.api.account."
	resourceZone    = "com.cloudflare.api.account.zone."
)

// role sends a role and returns its alias. Those of Cloudflare are the same in
// every account.
func (a *accountScrape) role(id, name, description string) (string, error) {
	alias := "cloudflare://role/" + id
	return alias, a.entity(alias, protocol.Record{Role: &protocol.Role{Aliases: []string{alias}, Name: name, Type: "Cloudflare", Description: description}})
}

func (a *accountScrape) user(email, name string) (string, error) {
	alias := person(email)
	if name = strings.TrimSpace(name); name == "" {
		name = alias
	}
	return alias, a.entity(alias, protocol.Record{User: &protocol.User{Aliases: []string{alias}, Name: name, Type: "Cloudflare::User", Email: alias, Tenant: a.account.ID}})
}

func (a *accountScrape) accountRef() protocol.Ref {
	return protocol.Ref{Type: typeAccount, ID: accountID(a.account.ID)}
}

func (a *accountScrape) members(ctx context.Context) error {
	members, err := a.api.Members(ctx, a.account.ID)
	if err != nil {
		return a.failed("members of "+a.account.Name, "Account Settings Read", includeAccess, err)
	}
	for _, member := range members {
		// One that was only invited has no access yet.
		if member.Status != "accepted" {
			continue
		}
		email := member.Email
		if email == "" {
			email = member.User.Email
		}
		user, err := a.user(email, member.User.FirstName+" "+member.User.LastName)
		if err != nil {
			return err
		}
		if err := a.memberAccess(user, member); err != nil {
			return err
		}
	}
	return nil
}

// memberAccess is on the account, also for a policy that is for a part of it:
// the source then names that part.
func (a *accountScrape) memberAccess(user string, member inventory.Member) error {
	grant := func(id, name, description, source string) error {
		role, err := a.role(id, name, description)
		if err != nil {
			return err
		}
		return a.emit(protocol.Record{Access: &protocol.Access{Config: a.accountRef(), User: user, Role: role, Source: source}})
	}
	for _, role := range member.Roles {
		if err := grant(role.ID, role.Name, role.Description, sourceMember); err != nil {
			return err
		}
	}
	for _, policy := range member.Policies {
		if policy.Access != allow {
			continue
		}
		source := sourceMember
		if names := resourceGroupNames(policy.ResourceGroups); names != "" {
			source += ": " + names
		}
		for _, permission := range policy.PermissionGroups {
			if slices.ContainsFunc(member.Roles, func(r inventory.Role) bool { return r.ID == permission.ID }) {
				continue // it was given as a role
			}
			if err := grant(permission.ID, permission.Name, "", source); err != nil {
				return err
			}
		}
	}
	return nil
}

func resourceGroupNames(groups []inventory.ResourceGroup) string {
	var names []string
	for _, group := range groups {
		if group.Name != "" {
			names = append(names, group.Name)
		}
	}
	return strings.Join(names, ", ")
}

// tokens are users too: what has one can do all that it can.
func (a *accountScrape) tokens(ctx context.Context) error {
	tokens, err := a.api.Tokens(ctx, a.account.ID)
	if err != nil {
		return a.failed("API tokens of "+a.account.Name, "Account API Tokens Read", includeAccess, err)
	}
	for _, token := range tokens {
		if token.Status != "active" {
			continue
		}
		alias := a.id("token", token.ID)
		if err := a.entity(alias, protocol.Record{User: &protocol.User{Aliases: []string{alias}, Name: token.Name, Type: "Cloudflare::APIToken", Tenant: a.account.ID, CreatedAt: token.IssuedOn}}); err != nil {
			return err
		}
		for _, policy := range token.Policies {
			if policy.Effect != allow {
				continue
			}
			for _, config := range a.tokenTargets(policy) {
				for _, permission := range policy.PermissionGroups {
					role, err := a.role(permission.ID, permission.Name, "")
					if err != nil {
						return err
					}
					if err := a.emit(protocol.Record{Access: &protocol.Access{Config: config, User: alias, Role: role, Source: sourceToken}}); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// tokenTargets are the configs that a policy is for. One for every zone, or for
// something that is not scraped, is for the account.
func (a *accountScrape) tokenTargets(policy inventory.TokenPolicy) []protocol.Ref {
	var targets []protocol.Ref
	for resource := range policy.Resources {
		target := a.accountRef()
		if zone, ok := strings.CutPrefix(resource, resourceZone); ok && a.config.includes(includeZones) &&
			slices.ContainsFunc(a.zones, func(z inventory.Zone) bool { return z.ID == zone }) {
			target = protocol.Ref{Type: typeZone, ID: a.id("zone", zone)}
		} else if other, ok := strings.CutPrefix(resource, resourceAccount); ok && !strings.Contains(other, ".") && other != "*" && other != a.account.ID {
			continue // it is another account's
		}
		if !slices.Contains(targets, target) {
			targets = append(targets, target)
		}
	}
	slices.SortFunc(targets, func(x, y protocol.Ref) int { return strings.Compare(x.ID, y.ID) })
	return targets
}

func (a *accountScrape) applications(ctx context.Context) error {
	if err := a.accessGroups(ctx); err != nil {
		return err
	}
	applications, err := a.api.AccessApplications(ctx, a.account.ID)
	if err != nil {
		return a.failed("Access applications of "+a.account.Name, "Access: Apps and Policies Read", includeAccess, err)
	}
	for _, application := range applications {
		config := a.newConfig(typeApplication, a.id("access-app", application.ID), application.Name, application.Raw)
		if config.Name == "" {
			config.Name = application.ID // the app launcher has none
		}
		config.Aliases, config.CreatedAt = []string{application.ID}, application.CreatedAt
		config.Labels = map[string]string{"type": application.Type}
		policies, err := a.api.AccessPolicies(ctx, a.account.ID, application.ID)
		if err != nil {
			if err := a.failed("policies of "+config.Name, "Access: Apps and Policies Read", includeAccess, err); err != nil {
				return err
			}
		} else {
			raws := make([]any, 0, len(policies))
			for _, policy := range policies {
				raws = append(raws, policy.Raw)
			}
			if config.Config, err = with(application.Raw, map[string]any{"policies": raws}); err != nil {
				return err
			}
		}
		if err := a.emit(protocol.Record{Config: &config}); err != nil {
			return err
		}
		for _, policy := range policies {
			if err := a.policyAccess(config.Ref(), policy); err != nil {
				return err
			}
		}
	}
	return nil
}

// policyAccess is who a policy lets in. What it requires besides, and whom it
// leaves out in a way other than by email, is only in the application's config.
func (a *accountScrape) policyAccess(application protocol.Ref, policy inventory.AccessPolicy) error {
	if policy.Decision != allow && policy.Decision != "bypass" && policy.Decision != "non_identity" {
		return nil
	}
	role, err := a.role("access-"+policy.Decision, "Access "+policy.Decision, "")
	if err != nil {
		return err
	}
	excluded := map[string]bool{}
	for _, rule := range policy.Exclude {
		excluded[person(rule.Field("email", "email"))] = true
	}
	for _, rule := range policy.Include {
		access := protocol.Access{Config: application, Role: role, Source: sourcePolicy + ": " + policy.Name}
		if email := rule.Field("email", "email"); email != "" {
			if excluded[person(email)] {
				continue
			}
			access.User, err = a.user(email, "")
		} else {
			access.Group, err = a.ruleGroup(rule)
		}
		if err != nil {
			return err
		}
		if err := a.emit(protocol.Record{Access: &access}); err != nil {
			return err
		}
	}
	return nil
}

// ruleGroup is everybody that a rule matches, as a group.
func (a *accountScrape) ruleGroup(rule inventory.AccessRule) (string, error) {
	group := func(alias, name, typ string) (string, error) {
		return alias, a.entity(alias, protocol.Record{Group: &protocol.Group{Aliases: []string{alias}, Name: name, Type: typ, Tenant: a.account.ID}})
	}
	if id := rule.Field("group", "id"); id != "" {
		// Its name was sent with the Access groups, unless they could not be read.
		return group(a.id("access-group", id), id, "Cloudflare::AccessGroup")
	}
	if domain := rule.Field("email_domain", "domain"); domain != "" {
		return group("email-domain://"+strings.ToLower(domain), "*@"+strings.ToLower(domain), "EmailDomain")
	}
	if _, ok := rule["everyone"]; ok {
		return group(a.id("access-rule", "everyone"), "Everyone", "Cloudflare::AccessRule")
	}
	kinds := make([]string, 0, len(rule))
	for kind := range rule {
		kinds = append(kinds, kind)
	}
	slices.Sort(kinds)
	kind := strings.Join(kinds, "+")
	return group(a.id("access-rule", kind), "Anyone matching "+kind, "Cloudflare::AccessRule")
}

// accessGroups sends the groups, with the members that are named by email.
func (a *accountScrape) accessGroups(ctx context.Context) error {
	groups, err := a.api.AccessGroups(ctx, a.account.ID)
	if err != nil {
		return a.failed("Access groups of "+a.account.Name, "Access: Organizations, Identity Providers, and Groups Read", includeAccess, err)
	}
	for _, group := range groups {
		alias := a.id("access-group", group.ID)
		if err := a.entity(alias, protocol.Record{Group: &protocol.Group{Aliases: []string{alias}, Name: group.Name, Type: "Cloudflare::AccessGroup", Tenant: a.account.ID}}); err != nil {
			return err
		}
		excluded := map[string]bool{}
		for _, rule := range group.Exclude {
			excluded[person(rule.Field("email", "email"))] = true
		}
		for _, rule := range group.Include {
			email := rule.Field("email", "email")
			if email == "" || excluded[person(email)] {
				continue
			}
			user, err := a.user(email, "")
			if err != nil {
				return err
			}
			if err := a.emit(protocol.Record{Membership: &protocol.Membership{User: user, Group: alias}}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *accountScrape) tunnels(ctx context.Context) error {
	tunnels, err := a.api.Tunnels(ctx, a.account.ID)
	if err != nil {
		return a.failed("tunnels of "+a.account.Name, "Cloudflare Tunnel Read", includeAccess, err)
	}
	for _, tunnel := range tunnels {
		config := a.newConfig(typeTunnel, a.id("tunnel", tunnel.ID), tunnel.Name, tunnel.Raw)
		config.Aliases, config.CreatedAt = []string{tunnel.ID}, tunnel.CreatedAt
		config.Status, config.Health = tunnel.Status, tunnelHealth(tunnel.Status)
		a.serves(tunnel.ID+".cfargotunnel.com", config.Ref())
		configuration, err := a.api.TunnelConfiguration(ctx, a.account.ID, tunnel.ID)
		if err != nil {
			if err := a.failed("configuration of the tunnel "+tunnel.Name, "Cloudflare Tunnel Read", includeAccess, err); err != nil {
				return err
			}
		} else if configuration.Config != nil {
			if config.Config, err = with(tunnel.Raw, map[string]any{"configuration": configuration.Raw}); err != nil {
				return err
			}
		}
		if err := a.emit(protocol.Record{Config: &config}); err != nil {
			return err
		}
	}
	return nil
}

func tunnelHealth(status string) string {
	switch status {
	case "healthy":
		return "healthy"
	case "degraded":
		return "warning"
	case "down":
		return "unhealthy"
	}
	return "unknown" // inactive: it was never run
}
