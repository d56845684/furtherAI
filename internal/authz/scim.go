package authz

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/httpx"
)

// SCIM 2.0 provisioning (RFC 7643/7644) for one tenant: the IdP (Entra,
// Okta, Keycloak via a SCIM client) pushes users and groups, so authz.subjects
// and dept_ids follow the directory instead of the admin UI. Groups map to
// departments: a Group's displayName (lower-cased, [a-z0-9_-]) is the dept id.
// Users are never deleted — DELETE and active=false both disable, so audit
// rows keep their subject. Every call runs as system:scim with reason "scim".
// ponytail: filter supports `userName eq`, `externalId eq`, `displayName eq`
// only; no bulk, no sorting, no ETags. Add when an IdP asks.

const (
	scimUser  = "urn:ietf:params:scim:api:messages:2.0:ListResponse"
	scimPatch = "urn:ietf:params:scim:api:messages:2.0:PatchOp"
	scimErr   = "urn:ietf:params:scim:api:messages:2.0:Error"
	userSchem = "urn:ietf:params:scim:schemas:core:2.0:User"
	grpSchema = "urn:ietf:params:scim:schemas:core:2.0:Group"
)

type SCIM struct {
	Svc    *Service
	Token  string // bearer the IdP presents
	Tenant string
	Base   string // external base URL for meta.location, e.g. https://authz.example.com/scim/v2
}

var deptIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

func (sc *SCIM) Routes(mux *http.ServeMux) {
	h := func(f func(http.ResponseWriter, *http.Request, pgx.Tx) error) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if sc.Token == "" || subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")), []byte(sc.Token)) != 1 {
				scimError(w, http.StatusUnauthorized, "invalid bearer token")
				return
			}
			ac := audit.ForService("scim", httpx.RequestIDFrom(r.Context()))
			ac.Channel, ac.Reason, ac.TenantID = audit.ChannelAdmin, "scim", sc.Tenant
			ac.UserAgent = r.UserAgent()
			err := audit.WithContext(r.Context(), sc.Svc.DB, ac, func(tx pgx.Tx) error { return f(w, r, tx) })
			var d *Denied
			if errors.As(err, &d) {
				scimError(w, d.Status, d.Detail)
			} else if err != nil {
				scimError(w, http.StatusInternalServerError, "internal error")
			}
		})
	}
	mux.Handle("GET /scim/v2/ServiceProviderConfig", h(sc.serviceProviderConfig))
	mux.Handle("GET /scim/v2/ResourceTypes", h(sc.resourceTypes))
	mux.Handle("GET /scim/v2/Schemas", h(sc.schemas))
	mux.Handle("GET /scim/v2/Users", h(sc.listUsers))
	mux.Handle("POST /scim/v2/Users", h(sc.createUser))
	mux.Handle("GET /scim/v2/Users/{id}", h(sc.getUser))
	mux.Handle("PUT /scim/v2/Users/{id}", h(sc.putUser))
	mux.Handle("PATCH /scim/v2/Users/{id}", h(sc.patchUser))
	mux.Handle("DELETE /scim/v2/Users/{id}", h(sc.deleteUser))
	mux.Handle("GET /scim/v2/Groups", h(sc.listGroups))
	mux.Handle("POST /scim/v2/Groups", h(sc.createGroup))
	mux.Handle("GET /scim/v2/Groups/{id}", h(sc.getGroup))
	mux.Handle("PUT /scim/v2/Groups/{id}", h(sc.putGroup))
	mux.Handle("PATCH /scim/v2/Groups/{id}", h(sc.patchGroup))
	mux.Handle("DELETE /scim/v2/Groups/{id}", h(sc.deleteGroup))
}

func scimError(w http.ResponseWriter, status int, detail string) {
	w.Header().Set("Content-Type", "application/scim+json")
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"schemas":["%s"],"status":"%d","detail":%s}`, scimErr, status, strconv.Quote(detail))
}

func scimJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/scim+json")
	httpx.WriteJSON(w, status, v)
}

func (sc *SCIM) serviceProviderConfig(w http.ResponseWriter, r *http.Request, _ pgx.Tx) error {
	scimJSON(w, 200, map[string]any{
		"schemas": []string{"urn:ietf:params:scim:schemas:core:2.0:ServiceProviderConfig"},
		"patch":   map[string]any{"supported": true}, "bulk": map[string]any{"supported": false, "maxOperations": 0, "maxPayloadSize": 0},
		"filter": map[string]any{"supported": true, "maxResults": 200}, "changePassword": map[string]any{"supported": false},
		"sort": map[string]any{"supported": false}, "etag": map[string]any{"supported": false},
		"authenticationSchemes": []map[string]any{{"type": "oauthbearertoken", "name": "Bearer token", "description": "Long-lived provisioning token"}},
	})
	return nil
}

func (sc *SCIM) resourceTypes(w http.ResponseWriter, r *http.Request, _ pgx.Tx) error {
	scimJSON(w, 200, []map[string]any{
		{"schemas": []string{"urn:ietf:params:scim:schemas:core:2.0:ResourceType"}, "id": "User", "name": "User", "endpoint": "/Users", "schema": userSchem},
		{"schemas": []string{"urn:ietf:params:scim:schemas:core:2.0:ResourceType"}, "id": "Group", "name": "Group", "endpoint": "/Groups", "schema": grpSchema},
	})
	return nil
}

func (sc *SCIM) schemas(w http.ResponseWriter, r *http.Request, _ pgx.Tx) error {
	scimJSON(w, 200, []map[string]any{{"id": userSchem, "name": "User"}, {"id": grpSchema, "name": "Group"}})
	return nil
}

// ───────────────────────── users ─────────────────────────

type scimSubject struct {
	ID, DisplayName, UserName, Email *string
	Depts                            []string
	Disabled                         bool
	Created, Updated                 time.Time
}

const subjCols = `id, display_name, user_name, email, dept_ids, disabled, created_at, updated_at FROM authz.subjects`

func scanSubj(row pgx.CollectableRow) (scimSubject, error) {
	var s scimSubject
	err := row.Scan(&s.ID, &s.DisplayName, &s.UserName, &s.Email, &s.Depts, &s.Disabled, &s.Created, &s.Updated)
	return s, err
}

func (sc *SCIM) userJSON(s scimSubject) map[string]any {
	groups := make([]map[string]any, 0, len(s.Depts))
	for _, d := range s.Depts {
		groups = append(groups, map[string]any{"value": d, "display": d, "$ref": sc.Base + "/Groups/" + d})
	}
	var emails []map[string]any
	if s.Email != nil && *s.Email != "" {
		emails = []map[string]any{{"value": *s.Email, "primary": true}}
	}
	return map[string]any{
		"schemas": []string{userSchem}, "id": *s.ID, "externalId": *s.ID,
		"userName": deref(s.UserName), "displayName": deref(s.DisplayName), "name": map[string]any{"formatted": deref(s.DisplayName)},
		"active": !s.Disabled, "emails": emails, "groups": groups,
		"meta": map[string]any{"resourceType": "User", "created": s.Created, "lastModified": s.Updated, "location": sc.Base + "/Users/" + *s.ID},
	}
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// filter: attr eq "value" (userName / externalId / id / displayName / emails.value)
var filterRe = regexp.MustCompile(`^(\w+(?:\.\w+)?)\s+eq\s+"([^"]*)"$`)

func (sc *SCIM) listUsers(w http.ResponseWriter, r *http.Request, tx pgx.Tx) error {
	q := r.URL.Query()
	where, arg := "", ""
	if f := strings.TrimSpace(q.Get("filter")); f != "" {
		m := filterRe.FindStringSubmatch(f)
		if m == nil {
			return bad(http.StatusBadRequest, "scim.filter", "only `attr eq \"value\"` filters are supported")
		}
		arg = m[2]
		switch strings.ToLower(m[1]) {
		case "username":
			where = " AND lower(user_name) = lower($2)"
		case "externalid", "id":
			where = " AND id = $2"
		case "displayname":
			where = " AND display_name = $2"
		case "emails.value":
			where = " AND lower(email) = lower($2)"
		default:
			return bad(http.StatusBadRequest, "scim.filter", "unsupported filter attribute "+m[1])
		}
	}
	start, _ := strconv.Atoi(q.Get("startIndex"))
	if start < 1 {
		start = 1
	}
	count, _ := strconv.Atoi(q.Get("count"))
	if count < 1 || count > 200 {
		count = 100
	}
	var total int
	args := []any{sc.Tenant}
	if where != "" {
		args = append(args, arg)
	}
	if err := tx.QueryRow(r.Context(), `SELECT count(*) FROM authz.subjects WHERE tenant_id = $1`+where, args...).Scan(&total); err != nil {
		return err
	}
	rows, _ := tx.Query(r.Context(), `SELECT `+subjCols+` WHERE tenant_id = $1`+where+` ORDER BY created_at, id OFFSET `+strconv.Itoa(start-1)+` LIMIT `+strconv.Itoa(count), args...)
	items, err := pgx.CollectRows(rows, scanSubj)
	if err != nil {
		return err
	}
	res := make([]map[string]any, 0, len(items))
	for _, s := range items {
		res = append(res, sc.userJSON(s))
	}
	scimJSON(w, 200, map[string]any{"schemas": []string{scimUser}, "totalResults": total, "startIndex": start, "itemsPerPage": len(res), "Resources": res})
	return nil
}

func (sc *SCIM) load(ctx context.Context, tx pgx.Tx, id string) (scimSubject, error) {
	rows, _ := tx.Query(ctx, `SELECT `+subjCols+` WHERE tenant_id = $1 AND id = $2`, sc.Tenant, id)
	s, err := pgx.CollectExactlyOneRow(rows, scanSubj)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, bad(http.StatusNotFound, "scim.not_found", "User "+id+" not found")
	}
	return s, err
}

type scimUserIn struct {
	ExternalID  string `json:"externalId"`
	UserName    string `json:"userName"`
	DisplayName string `json:"displayName"`
	Name        struct {
		Formatted  string `json:"formatted"`
		GivenName  string `json:"givenName"`
		FamilyName string `json:"familyName"`
	} `json:"name"`
	Active *bool `json:"active"`
	Emails []struct {
		Value   string `json:"value"`
		Primary bool   `json:"primary"`
	} `json:"emails"`
}

func (u scimUserIn) display() string {
	switch {
	case u.DisplayName != "":
		return u.DisplayName
	case u.Name.Formatted != "":
		return u.Name.Formatted
	case u.Name.GivenName != "" || u.Name.FamilyName != "":
		return strings.TrimSpace(u.Name.GivenName + " " + u.Name.FamilyName)
	}
	return u.UserName
}

func (u scimUserIn) email() *string {
	for _, e := range u.Emails {
		if e.Primary && e.Value != "" {
			return &e.Value
		}
	}
	for _, e := range u.Emails {
		if e.Value != "" {
			return &e.Value
		}
	}
	return nil
}

func (sc *SCIM) event(ctx context.Context, tx pgx.Tx, action, id string, details map[string]any) error {
	_, err := sc.Svc.Audit.Log(ctx, tx, audit.Event{Category: audit.CategoryPermission, Action: action, Outcome: audit.OutcomeSuccess,
		ResourceType: "subject", ResourceIDs: []string{id}, TenantID: sc.Tenant, Details: details, Justification: "scim"})
	return err
}

func (sc *SCIM) createUser(w http.ResponseWriter, r *http.Request, tx pgx.Tx) error {
	var u scimUserIn
	if err := scimDecode(r, &u); err != nil || u.UserName == "" {
		return bad(http.StatusBadRequest, "scim.invalid", "userName required")
	}
	id := u.ExternalID // the IdP's immutable id — must equal the token `sub` the user will log in with
	if id == "" {
		id = httpx.NewUUID()
	}
	if !idRe.MatchString(id) {
		return bad(http.StatusBadRequest, "scim.invalid", "externalId must match [a-zA-Z0-9_:@.-]{1,128}")
	}
	var exists int
	if err := tx.QueryRow(r.Context(), `SELECT count(*) FROM authz.subjects WHERE tenant_id = $1 AND (id = $2 OR lower(user_name) = lower($3))`, sc.Tenant, id, u.UserName).Scan(&exists); err != nil {
		return err
	}
	if exists > 0 {
		return bad(http.StatusConflict, "scim.uniqueness", "user already exists")
	}
	active := u.Active == nil || *u.Active
	if _, err := tx.Exec(r.Context(), `INSERT INTO authz.subjects (id, tenant_id, display_name, user_name, email, disabled) VALUES ($1, $2, $3, $4, $5, $6)`,
		id, sc.Tenant, u.display(), u.UserName, u.email(), !active); err != nil {
		return err
	}
	if err := sc.event(r.Context(), tx, "scim.user.create", id, map[string]any{"user_name": u.UserName, "active": active}); err != nil {
		return err
	}
	s, err := sc.load(r.Context(), tx, id)
	if err != nil {
		return err
	}
	w.Header().Set("Location", sc.Base+"/Users/"+id)
	scimJSON(w, http.StatusCreated, sc.userJSON(s))
	return nil
}

func (sc *SCIM) getUser(w http.ResponseWriter, r *http.Request, tx pgx.Tx) error {
	s, err := sc.load(r.Context(), tx, r.PathValue("id"))
	if err != nil {
		return err
	}
	scimJSON(w, 200, sc.userJSON(s))
	return nil
}

// putUser replaces the mutable attributes (dept membership is owned by Groups).
func (sc *SCIM) putUser(w http.ResponseWriter, r *http.Request, tx pgx.Tx) error {
	s, err := sc.load(r.Context(), tx, r.PathValue("id"))
	if err != nil {
		return err
	}
	var u scimUserIn
	if err := scimDecode(r, &u); err != nil || u.UserName == "" {
		return bad(http.StatusBadRequest, "scim.invalid", "userName required")
	}
	active := u.Active == nil || *u.Active
	if _, err := tx.Exec(r.Context(), `UPDATE authz.subjects SET display_name = $3, user_name = $4, email = $5, disabled = $6 WHERE tenant_id = $1 AND id = $2`,
		sc.Tenant, *s.ID, u.display(), u.UserName, u.email(), !active); err != nil {
		return err
	}
	if err := sc.event(r.Context(), tx, "scim.user.update", *s.ID, map[string]any{"active": active}); err != nil {
		return err
	}
	return sc.getUser(w, r, tx)
}

type patchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value"`
}

func (sc *SCIM) patchUser(w http.ResponseWriter, r *http.Request, tx pgx.Tx) error {
	s, err := sc.load(r.Context(), tx, r.PathValue("id"))
	if err != nil {
		return err
	}
	var body struct {
		Operations []patchOp `json:"Operations"`
	}
	if err := scimDecode(r, &body); err != nil || len(body.Operations) == 0 {
		return bad(http.StatusBadRequest, "scim.invalid", "Operations required")
	}
	set := map[string]any{}
	for _, op := range body.Operations {
		if strings.ToLower(op.Op) != "replace" && strings.ToLower(op.Op) != "add" {
			return bad(http.StatusBadRequest, "scim.invalid", "only add/replace are supported on Users")
		}
		// either {path:"active", value:false} or {value:{"active":false,...}}
		attrs := map[string]any{}
		if op.Path != "" {
			attrs[strings.ToLower(op.Path)] = op.Value
		} else if m, ok := op.Value.(map[string]any); ok {
			for k, v := range m {
				attrs[strings.ToLower(k)] = v
			}
		}
		for k, v := range attrs {
			switch k {
			case "active":
				b, _ := v.(bool)
				if sv, ok := v.(string); ok {
					b = strings.EqualFold(sv, "true")
				}
				set["disabled"] = !b
			case "displayname", "name.formatted":
				set["display_name"], _ = v.(string)
			case "username":
				set["user_name"], _ = v.(string)
			case "emails", "emails[primary eq true].value":
				if sv, ok := v.(string); ok {
					set["email"] = sv
				} else if list, ok := v.([]any); ok && len(list) > 0 {
					if m, ok := list[0].(map[string]any); ok {
						set["email"], _ = m["value"].(string)
					}
				}
			}
		}
	}
	if len(set) == 0 {
		return bad(http.StatusBadRequest, "scim.invalid", "no supported attribute in Operations")
	}
	if _, err := tx.Exec(r.Context(), `UPDATE authz.subjects SET
			disabled = coalesce($3, disabled), display_name = coalesce($4, display_name), user_name = coalesce($5, user_name), email = coalesce($6, email)
		WHERE tenant_id = $1 AND id = $2`, sc.Tenant, *s.ID, optBool(set["disabled"]), optStr(set["display_name"]), optStr(set["user_name"]), optStr(set["email"])); err != nil {
		return err
	}
	action := "scim.user.update"
	if d, ok := set["disabled"].(bool); ok {
		action = map[bool]string{true: "scim.user.deactivate", false: "scim.user.activate"}[d]
	}
	if err := sc.event(r.Context(), tx, action, *s.ID, map[string]any{"changed": keysOf(set)}); err != nil {
		return err
	}
	return sc.getUser(w, r, tx)
}

func optBool(v any) *bool {
	b, ok := v.(bool)
	if !ok {
		return nil
	}
	return &b
}
func optStr(v any) *string {
	s, ok := v.(string)
	if !ok {
		return nil
	}
	return &s
}
func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// deleteUser disables (RFC 7644 allows soft-delete semantics; audit rows must keep their subject).
func (sc *SCIM) deleteUser(w http.ResponseWriter, r *http.Request, tx pgx.Tx) error {
	s, err := sc.load(r.Context(), tx, r.PathValue("id"))
	if err != nil {
		return err
	}
	if _, err := tx.Exec(r.Context(), `UPDATE authz.subjects SET disabled = true WHERE tenant_id = $1 AND id = $2`, sc.Tenant, *s.ID); err != nil {
		return err
	}
	if err := sc.event(r.Context(), tx, "scim.user.deactivate", *s.ID, map[string]any{"via": "DELETE"}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// ───────────────────────── groups = departments ─────────────────────────

func deptOf(displayName string) (string, error) {
	id := strings.ToLower(strings.TrimSpace(displayName))
	id = strings.NewReplacer(" ", "_", "/", "-").Replace(id)
	if !deptIDRe.MatchString(id) {
		return "", bad(http.StatusBadRequest, "scim.invalid", "group displayName must map to [a-z0-9_-]{1,64}: "+displayName)
	}
	return id, nil
}

func (sc *SCIM) groupJSON(ctx context.Context, tx pgx.Tx, dept string) (map[string]any, error) {
	rows, _ := tx.Query(ctx, `SELECT id, coalesce(display_name, '') FROM authz.subjects WHERE tenant_id = $1 AND $2 = ANY (dept_ids) ORDER BY id`, sc.Tenant, dept)
	type m struct{ ID, Name string }
	members, err := pgx.CollectRows(rows, pgx.RowToStructByPos[m])
	if err != nil {
		return nil, err
	}
	ms := make([]map[string]any, 0, len(members))
	for _, x := range members {
		ms = append(ms, map[string]any{"value": x.ID, "display": x.Name, "$ref": sc.Base + "/Users/" + x.ID})
	}
	return map[string]any{"schemas": []string{grpSchema}, "id": dept, "externalId": dept, "displayName": dept, "members": ms,
		"meta": map[string]any{"resourceType": "Group", "location": sc.Base + "/Groups/" + dept}}, nil
}

func (sc *SCIM) depts(ctx context.Context, tx pgx.Tx) ([]string, error) {
	rows, _ := tx.Query(ctx, `SELECT DISTINCT unnest(dept_ids) AS d FROM authz.subjects WHERE tenant_id = $1 ORDER BY 1`, sc.Tenant)
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (sc *SCIM) listGroups(w http.ResponseWriter, r *http.Request, tx pgx.Tx) error {
	depts, err := sc.depts(r.Context(), tx)
	if err != nil {
		return err
	}
	if f := strings.TrimSpace(r.URL.Query().Get("filter")); f != "" {
		m := filterRe.FindStringSubmatch(f)
		if m == nil || (strings.ToLower(m[1]) != "displayname" && strings.ToLower(m[1]) != "id" && strings.ToLower(m[1]) != "externalid") {
			return bad(http.StatusBadRequest, "scim.filter", "only displayName/id eq filters are supported on Groups")
		}
		want, _ := deptOf(m[2])
		depts = slices.DeleteFunc(depts, func(d string) bool { return d != want })
	}
	res := make([]map[string]any, 0, len(depts))
	for _, d := range depts {
		g, err := sc.groupJSON(r.Context(), tx, d)
		if err != nil {
			return err
		}
		res = append(res, g)
	}
	scimJSON(w, 200, map[string]any{"schemas": []string{scimUser}, "totalResults": len(res), "startIndex": 1, "itemsPerPage": len(res), "Resources": res})
	return nil
}

type scimGroupIn struct {
	DisplayName string `json:"displayName"`
	Members     []struct {
		Value string `json:"value"`
	} `json:"members"`
}

func memberIDs(in scimGroupIn) []string {
	out := make([]string, 0, len(in.Members))
	for _, m := range in.Members {
		if m.Value != "" {
			out = append(out, m.Value)
		}
	}
	return out
}

// setMembers makes exactly `ids` carry the dept (others lose it).
func (sc *SCIM) setMembers(ctx context.Context, tx pgx.Tx, dept string, ids []string) error {
	if _, err := tx.Exec(ctx, `UPDATE authz.subjects SET dept_ids = array_remove(dept_ids, $2) WHERE tenant_id = $1 AND $2 = ANY (dept_ids) AND NOT (id = ANY ($3))`, sc.Tenant, dept, ids); err != nil {
		return err
	}
	return sc.addMembers(ctx, tx, dept, ids)
}

func (sc *SCIM) addMembers(ctx context.Context, tx pgx.Tx, dept string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	tag, err := tx.Exec(ctx, `UPDATE authz.subjects SET dept_ids = array_append(dept_ids, $2) WHERE tenant_id = $1 AND id = ANY ($3) AND NOT ($2 = ANY (dept_ids))`, sc.Tenant, dept, ids)
	if err != nil {
		return err
	}
	var known int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM authz.subjects WHERE tenant_id = $1 AND id = ANY ($2)`, sc.Tenant, ids).Scan(&known); err != nil {
		return err
	}
	if known != len(dedupe(ids)) {
		return bad(http.StatusBadRequest, "scim.invalid", "unknown member id in members")
	}
	_ = tag
	return nil
}

func (sc *SCIM) removeMembers(ctx context.Context, tx pgx.Tx, dept string, ids []string) error {
	_, err := tx.Exec(ctx, `UPDATE authz.subjects SET dept_ids = array_remove(dept_ids, $2) WHERE tenant_id = $1 AND id = ANY ($3) AND $2 = ANY (dept_ids)`, sc.Tenant, dept, ids)
	return err
}

func (sc *SCIM) createGroup(w http.ResponseWriter, r *http.Request, tx pgx.Tx) error {
	var g scimGroupIn
	if err := scimDecode(r, &g); err != nil || g.DisplayName == "" {
		return bad(http.StatusBadRequest, "scim.invalid", "displayName required")
	}
	dept, err := deptOf(g.DisplayName)
	if err != nil {
		return err
	}
	if err := sc.addMembers(r.Context(), tx, dept, memberIDs(g)); err != nil {
		return err
	}
	if err := sc.event(r.Context(), tx, "scim.group.update", dept, map[string]any{"members": len(g.Members), "op": "create"}); err != nil {
		return err
	}
	out, err := sc.groupJSON(r.Context(), tx, dept)
	if err != nil {
		return err
	}
	w.Header().Set("Location", sc.Base+"/Groups/"+dept)
	scimJSON(w, http.StatusCreated, out)
	return nil
}

func (sc *SCIM) getGroup(w http.ResponseWriter, r *http.Request, tx pgx.Tx) error {
	dept, err := deptOf(r.PathValue("id"))
	if err != nil {
		return err
	}
	out, err := sc.groupJSON(r.Context(), tx, dept)
	if err != nil {
		return err
	}
	scimJSON(w, 200, out)
	return nil
}

func (sc *SCIM) putGroup(w http.ResponseWriter, r *http.Request, tx pgx.Tx) error {
	dept, err := deptOf(r.PathValue("id"))
	if err != nil {
		return err
	}
	var g scimGroupIn
	if err := scimDecode(r, &g); err != nil {
		return bad(http.StatusBadRequest, "scim.invalid", "bad body")
	}
	if err := sc.setMembers(r.Context(), tx, dept, memberIDs(g)); err != nil {
		return err
	}
	if err := sc.event(r.Context(), tx, "scim.group.update", dept, map[string]any{"members": len(g.Members), "op": "replace"}); err != nil {
		return err
	}
	return sc.getGroup(w, r, tx)
}

func (sc *SCIM) patchGroup(w http.ResponseWriter, r *http.Request, tx pgx.Tx) error {
	dept, err := deptOf(r.PathValue("id"))
	if err != nil {
		return err
	}
	var body struct {
		Operations []patchOp `json:"Operations"`
	}
	if err := scimDecode(r, &body); err != nil || len(body.Operations) == 0 {
		return bad(http.StatusBadRequest, "scim.invalid", "Operations required")
	}
	for _, op := range body.Operations {
		ids := valueMembers(op.Value)
		// Entra/Okta remove form: path = members[value eq "<id>"]
		if m := regexp.MustCompile(`members\[value eq "([^"]+)"\]`).FindStringSubmatch(op.Path); m != nil {
			ids = append(ids, m[1])
		}
		switch strings.ToLower(op.Op) {
		case "add":
			err = sc.addMembers(r.Context(), tx, dept, ids)
		case "remove":
			err = sc.removeMembers(r.Context(), tx, dept, ids)
		case "replace":
			if strings.EqualFold(op.Path, "members") || op.Path == "" {
				err = sc.setMembers(r.Context(), tx, dept, ids)
			}
		default:
			return bad(http.StatusBadRequest, "scim.invalid", "unsupported op "+op.Op)
		}
		if err != nil {
			return err
		}
	}
	if err := sc.event(r.Context(), tx, "scim.group.update", dept, map[string]any{"ops": len(body.Operations)}); err != nil {
		return err
	}
	return sc.getGroup(w, r, tx)
}

func valueMembers(v any) []string {
	var out []string
	switch t := v.(type) {
	case []any:
		for _, x := range t {
			if m, ok := x.(map[string]any); ok {
				if id, _ := m["value"].(string); id != "" {
					out = append(out, id)
				}
			}
		}
	case map[string]any:
		if list, ok := t["members"].([]any); ok {
			return valueMembers(list)
		}
	}
	return out
}

func (sc *SCIM) deleteGroup(w http.ResponseWriter, r *http.Request, tx pgx.Tx) error {
	dept, err := deptOf(r.PathValue("id"))
	if err != nil {
		return err
	}
	if _, err := tx.Exec(r.Context(), `UPDATE authz.subjects SET dept_ids = array_remove(dept_ids, $2) WHERE tenant_id = $1 AND $2 = ANY (dept_ids)`, sc.Tenant, dept); err != nil {
		return err
	}
	if err := sc.event(r.Context(), tx, "scim.group.update", dept, map[string]any{"op": "delete"}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// scimDecode: IdPs send application/scim+json and extra schema attributes, so
// the strict httpx.DecodeJSON (json only, no unknown fields) does not apply.
func scimDecode(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
}
