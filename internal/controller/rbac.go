package controller

import (
	"fmt"
	"strings"

	"github.com/eirueimi/unified-cd/internal/authz"
)

// roleRanks defines the strict hierarchy viewer < developer < admin.
var roleRanks = map[string]int{"viewer": 1, "developer": 2, "admin": 3}

// roleRank returns the numeric rank of a role, or 0 for unknown/empty.
func roleRank(role string) int { return roleRanks[role] }

// RoleMapping is the OIDC-claim-to-role configuration.
type RoleMapping struct {
	RolesClaim  string
	RoleMap     map[string]string // claim value -> role
	UserMap     map[string]string // email or sub -> role
	DefaultRole string            // "" or "deny" => deny
}

// resolveRole determines a role from claim values and identity.
// Order: userMap(email, then sub) -> roleMap(highest rank) -> defaultRole.
// Returns ("", false) when the outcome is a denial.
func resolveRole(values []string, email, sub string, foldEmail bool, m RoleMapping) (string, bool) {
	role, _, ok := resolveRoleSource(values, email, sub, foldEmail, m)
	return role, ok
}

// resolveRoleSource is resolveRole plus a description of the config entry that
// decided the outcome: userMap["<email>"], userMap["<sub>"], roleMap["<value>"]
// or defaultRole. The source is empty when the outcome is a denial.
//
// When foldEmail is false, a userMap e-mail key that differs from the e-mail
// only by case does not match, but it must never loosen the outcome: a
// demotion or deny written in another case than the IdP sends would otherwise
// fall through to roleMap or defaultRole and give a higher role than before.
// Such a key is applied as a cap: the result is the lower of that entry's role
// and the role the person would otherwise get, and a deny entry denies.
func resolveRoleSource(values []string, email, sub string, foldEmail bool, m RoleMapping) (role, source string, ok bool) {
	role, source, ok = resolveRoleExact(values, email, sub, foldEmail, m)
	if foldEmail || email == "" {
		return role, source, ok
	}
	if _, exact := m.UserMap[email]; exact {
		return role, source, ok
	}
	key, found := authz.MatchEmailKey(m.UserMap, email, sub, true)
	if !found {
		return role, source, ok
	}
	capRole, capOK := normalizeRole(m.UserMap[key])
	capSource := fmt.Sprintf("userMap[%q] (matches the unverified e-mail only by case; applied as a cap)", key)
	switch {
	case !capOK:
		return "", "", false
	case !ok:
		return "", "", false
	case roleRank(capRole) < roleRank(role):
		return capRole, capSource, true
	}
	return role, source, ok
}

// resolveRoleExact is the resolution without the case-only cap of
// resolveRoleSource.
func resolveRoleExact(values []string, email, sub string, foldEmail bool, m RoleMapping) (role, source string, ok bool) {
	if email != "" {
		if key, found := authz.MatchEmailKey(m.UserMap, email, sub, foldEmail); found {
			role, ok = normalizeRole(m.UserMap[key])
			return role, sourceIf(ok, fmt.Sprintf("userMap[%q]", key)), ok
		}
	}
	if sub != "" {
		if r, found := m.UserMap[sub]; found {
			role, ok = normalizeRole(r)
			return role, sourceIf(ok, fmt.Sprintf("userMap[%q]", sub)), ok
		}
	}
	best, bestValue := "", ""
	for _, v := range values {
		if r, found := m.RoleMap[v]; found && roleRank(r) > roleRank(best) {
			best, bestValue = r, v
		}
	}
	if best != "" {
		return best, fmt.Sprintf("roleMap[%q]", bestValue), true
	}
	role, ok = normalizeRole(m.DefaultRole)
	return role, sourceIf(ok, "defaultRole"), ok
}

func sourceIf(ok bool, source string) string {
	if !ok {
		return ""
	}
	return source
}

// normalizeRole rejects empty, "deny", and unknown roles.
func normalizeRole(r string) (string, bool) {
	if roleRank(r) == 0 { // covers "", "deny", and any unknown string
		return "", false
	}
	return r, true
}

// roleMapping builds a RoleMapping from the server's OIDC config.
func (s *Server) roleMapping() RoleMapping {
	if s.oidcCfg == nil {
		return RoleMapping{}
	}
	return RoleMapping{
		RolesClaim:  s.oidcCfg.RolesClaim,
		RoleMap:     s.oidcCfg.RoleMap,
		UserMap:     s.oidcCfg.UserMap,
		DefaultRole: s.oidcCfg.DefaultRole,
	}
}

// effectiveRolesClaim returns the roles-claim name in effect: the configured
// oidc.rolesClaim, or "groups" when it is unset. It is the single source for
// claim lookup and for the scope requested from the IdP.
func effectiveRolesClaim(name string) string {
	if name == "" {
		return "groups"
	}
	return name
}

// lookupClaim resolves a roles-claim name against decoded claims. An empty name
// means "groups". The name is first tried as an exact top-level key, so
// namespaced claims such as "https://example.com/roles" keep working; only when
// no such key exists is it split on "." and walked through nested objects (for
// example Keycloak's "realm_access.roles").
func lookupClaim(claims map[string]any, name string) (any, bool) {
	if name == "" {
		name = "groups"
	}
	if v, ok := claims[name]; ok {
		return v, true
	}
	if !strings.Contains(name, ".") {
		return nil, false
	}
	var cur any = claims
	for _, seg := range strings.Split(name, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[seg]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// extractRoleValues pulls the configured claim from a decoded claims map as
// a []string. Accepts a string, []string, or []any of strings. Defaults the
// claim name to "groups". Returns nil when the claim is absent. The claim name
// is resolved by lookupClaim: an exact top-level key first, then a
// "."-separated path into nested objects.
func extractRoleValues(claims map[string]any, rolesClaim string) []string {
	v, ok := lookupClaim(claims, rolesClaim)
	if !ok {
		return nil
	}
	switch t := v.(type) {
	case string:
		return []string{t}
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// identityGrants resolves an OIDC identity into its legacy role and effective
// grants: the role bundle from roleMap/userMap/defaultRole united with every
// oidc.permissions entry that matches. admitted is true when the legacy
// resolution succeeded or at least one permissions entry matched; role is ""
// when only permissions matched. A userMap demotion never suppresses matching
// permissions entries.
func (s *Server) identityGrants(values []string, email, sub string, foldEmail bool) (role string, g authz.Grants, admitted bool) {
	if s == nil {
		return "", authz.Grants{}, false
	}
	role, source, legacyOK := resolveRoleSource(values, email, sub, foldEmail, s.roleMapping())
	if legacyOK {
		g = authz.RoleGrants(role, fmt.Sprintf("role:%s (%s)", role, source))
	}
	var policy *authz.Policy
	if s.oidcCfg != nil {
		policy = s.oidcCfg.Policy
	}
	pg, matched := policy.Match(authz.Identity{Values: values, Email: email, Sub: sub, FoldEmail: foldEmail})
	return role, g.Union(pg), legacyOK || matched
}

// ceilingSet returns a PAT's permission ceiling: the explicit permission list
// when there is one, else the role bundle, else nil (no ceiling).
func ceilingSet(role string, perms []string) *authz.Set {
	if perms != nil {
		var set authz.Set
		for _, name := range perms {
			if p, ok := authz.Parse(name); ok {
				set = set.With(p)
			}
		}
		return &set
	}
	if role != "" {
		// An unknown role bundles nothing: fail closed to an empty ceiling.
		set, _ := authz.Bundle(role)
		return &set
	}
	return nil
}

// globalRoleOf returns the highest role bundle that g holds in full globally,
// or "" when it holds none. Service accounts have no roleMap, so this is the
// legacy role used to bound the role a PAT they mint may request.
func globalRoleOf(g authz.Grants) string {
	for _, role := range []string{"admin", "developer", "viewer"} {
		set, ok := authz.Bundle(role)
		if !ok {
			continue
		}
		held := true
		for _, name := range set.Names() {
			if p, ok := authz.Parse(name); !ok || !g.Can(p, "") {
				held = false
				break
			}
		}
		if held {
			return role
		}
	}
	return ""
}
