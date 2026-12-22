package scim

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"regexp"
	"strings"

	protocol "github.com/elimity-com/scim"
	protocolErrors "github.com/elimity-com/scim/errors"
	"github.com/elimity-com/scim/optional"
	"github.com/elimity-com/scim/schema"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

type Server struct {
	config      config.SCIMConfig
	protocol    http.Handler
	userHandler *userResourceHandler
}

func NewServer(st store.Store, cfg config.SCIMConfig, appURL string) *Server {
	userHandler := &userResourceHandler{store: st}
	groupHandler := &groupResourceHandler{store: st}
	server, err := protocol.NewServer(&protocol.ServerArgs{
		ServiceProviderConfig: &protocol.ServiceProviderConfig{
			DocumentationURI: optional.NewString("https://busnes.app/docs/scim"),
			SupportPatch:     true, SupportFiltering: true, MaxResults: 200,
			AuthenticationSchemes: []protocol.AuthenticationScheme{{Type: protocol.AuthenticationTypeOauthBearerToken, Name: "OAuth Bearer Token", Description: "RFC 6750 bearer token", SpecURI: optional.NewString("https://www.rfc-editor.org/rfc/rfc6750"), Primary: true}},
		},
		ResourceTypes: []protocol.ResourceType{
			{ID: optional.NewString("User"), Name: "User", Endpoint: "/Users", Description: optional.NewString("User Account"), Schema: schema.CoreUserSchema(), Handler: userHandler},
			{ID: optional.NewString("Group"), Name: "Group", Endpoint: "/Groups", Description: optional.NewString("Group Resource"), Schema: schema.CoreGroupSchema(), Handler: groupHandler},
		},
	}, protocol.WithBaseURL(strings.TrimRight(appURL, "/")+"/scim/v2"))
	if err != nil {
		return &Server{config: cfg, userHandler: userHandler, protocol: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "SCIM initialization failed", http.StatusInternalServerError)
		})}
	}
	return &Server{config: cfg, protocol: server, userHandler: userHandler}
}

// OnUserRevoked registers a callback invoked immediately when SCIM deletes or deactivates a user.
func (s *Server) OnUserRevoked(fn func(ctx context.Context, userID string)) {
	if s.userHandler != nil {
		s.userHandler.onUserRevoked = fn
	}
}

func (s *Server) RegisterRoutes(mux *http.ServeMux) {
	h := unavailableAs503(http.StripPrefix("/scim", s.protocol))
	mux.Handle("/scim/v2", h)
	mux.Handle("/scim/v2/", h)
}

func (s *Server) AuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/scim/v2") {
			next.ServeHTTP(w, r)
			return
		}
		if !s.config.Enabled {
			writeAuthError(w, http.StatusForbidden, "SCIM provisioning is disabled")
			return
		}
		parts := strings.Fields(r.Header.Get("Authorization"))
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || !constantTimeEqual(parts[1], s.config.BearerToken) {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			writeAuthError(w, http.StatusUnauthorized, "Invalid or missing bearer token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func constantTimeEqual(a, b string) bool {
	return len(a) == len(b) && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func writeAuthError(w http.ResponseWriter, status int, detail string) {
	w.Header().Set("Content-Type", "application/scim+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(protocolErrors.ScimError{Status: status, Detail: detail})
}

type userResourceHandler struct {
	store         store.Store
	onUserRevoked func(ctx context.Context, userID string)
}

func (h *userResourceHandler) Create(r *http.Request, attrs protocol.ResourceAttributes) (protocol.Resource, error) {
	username, _ := attrs["userName"].(string)
	user := &store.User{ID: "usr_" + crypto.RandomHex(12), Username: username, Email: primaryValue(attrs["emails"]), DisplayName: stringValue(attrs, "displayName", username), Role: primaryValue(attrs["roles"]), Status: statusFromActive(attrs), SSOProvider: "scim", SSOSubject: stringValue(attrs, "externalId", "")}
	if user.Role == "" {
		user.Role = "user"
	}
	if !validRole(user.Role) {
		return protocol.Resource{}, errRole
	}
	if err := h.store.Users().CreateUser(r.Context(), user); err != nil {
		return protocol.Resource{}, scimStoreError(err, user.ID)
	}
	_ = h.store.Audit().LogAudit(r.Context(), &store.AuditRecord{UserID: user.ID, Action: "scim.user.create", Resource: user.ID})
	return userResource(user), nil
}

func (h *userResourceHandler) Get(r *http.Request, id string) (protocol.Resource, error) {
	user, err := h.ownedUser(r, id)
	if err != nil {
		return protocol.Resource{}, err
	}
	return userResource(user), nil
}

// equalityFilter is the whole filter, not a fragment of it: a client asking whether userName X
// exists links to whatever comes back, so a partial or substring match updates the wrong user.
var equalityFilter = regexp.MustCompile(`^(?i:(userName|externalId|emails|emails\.value))\s+(?i:eq)\s+"([^"\\]*)"$`)

var filterFields = map[string]store.UserField{
	"username":     store.UserFieldUsername,
	"externalid":   store.UserFieldSubject,
	"emails":       store.UserFieldEmail,
	"emails.value": store.UserFieldEmail,
}

func (h *userResourceHandler) GetAll(r *http.Request, params protocol.ListRequestParams) (protocol.Page, error) {
	filter := store.UserFilter{Provider: "scim"}
	if raw := strings.TrimSpace(r.URL.Query().Get("filter")); raw != "" {
		match := equalityFilter.FindStringSubmatch(raw)
		if len(match) != 3 {
			return protocol.Page{}, protocolErrors.ScimErrorInvalidFilter
		}
		filter.Field, filter.Value = filterFields[strings.ToLower(match[1])], match[2]
	}
	users, total, err := h.store.Users().ListUsers(r.Context(), params.StartIndex-1, params.Count, filter)
	if err != nil {
		return protocol.Page{}, scimStoreError(err, "")
	}
	resources := make([]protocol.Resource, 0, len(users))
	for _, user := range users {
		resources = append(resources, userResource(user))
	}
	return protocol.Page{TotalResults: total, Resources: resources}, nil
}

// ownedUser returns a row SCIM created. Other providers' rows (KyIdentity, local) answer as
// absent: reading them leaks other directories, writing them overrides them.
func (h *userResourceHandler) ownedUser(r *http.Request, id string) (*store.User, error) {
	user, err := h.store.Users().GetUserByID(r.Context(), id)
	if err == nil && user.SSOProvider != "scim" {
		err = store.ErrNotFound
	}
	return user, scimStoreError(err, id)
}

func (h *userResourceHandler) Replace(r *http.Request, id string, attrs protocol.ResourceAttributes) (protocol.Resource, error) {
	user, err := h.ownedUser(r, id)
	if err != nil {
		return protocol.Resource{}, err
	}
	user.Username, _ = attrs["userName"].(string)
	user.Email = primaryValue(attrs["emails"])
	user.DisplayName = stringValue(attrs, "displayName", user.Username)
	if role := primaryValue(attrs["roles"]); role != "" {
		user.Role = role
	}
	user.Status = statusFromActive(attrs)
	if !validRole(user.Role) {
		return protocol.Resource{}, errRole
	}
	if err := h.updateProfile(r, user); err != nil {
		return protocol.Resource{}, scimStoreError(err, id)
	}
	return userResource(user), nil
}

func (h *userResourceHandler) Delete(r *http.Request, id string) error {
	if _, err := h.ownedUser(r, id); err != nil {
		return err
	}
	if err := h.store.Users().DeleteUser(r.Context(), id); err != nil {
		return scimStoreError(err, id)
	}
	if h.onUserRevoked != nil {
		h.onUserRevoked(r.Context(), id)
	}
	return nil
}

func (h *userResourceHandler) Patch(r *http.Request, id string, operations []protocol.PatchOperation) (protocol.Resource, error) {
	user, err := h.ownedUser(r, id)
	if err != nil {
		return protocol.Resource{}, err
	}
	for _, op := range operations {
		if op.Op == protocol.PatchOperationRemove {
			if op.Path == nil {
				continue // the library refuses a remove without a path
			}
			// Removing a grant leaves the least privilege, never the old value.
			switch strings.ToLower(op.Path.AttributePath.AttributeName) {
			case "roles", "role":
				user.Role = "user"
			case "active":
				user.Status = "inactive"
			}
			continue
		}
		if op.Path == nil {
			if values, ok := op.Value.(map[string]interface{}); ok {
				applyUserValues(user, values)
			}
			continue
		}
		applyUserValue(user, strings.ToLower(op.Path.String()), op.Value)
	}
	if !validRole(user.Role) {
		return protocol.Resource{}, errRole
	}
	if err := h.updateProfile(r, user); err != nil {
		return protocol.Resource{}, scimStoreError(err, id)
	}
	return userResource(user), nil
}

// updateProfile stores the change and, when it changes the role or status, deletes the user's
// sessions and grants in the same transaction: a failed delete fails the whole change, so the
// identity provider's retry finds it still to do (a change committed alone would look done).
func (h *userResourceHandler) updateProfile(r *http.Request, user *store.User) error {
	revoked, err := h.store.Users().UpdateProfileRevokingGrants(r.Context(), user)
	if err != nil {
		return err
	}
	if revoked && h.onUserRevoked != nil {
		h.onUserRevoked(r.Context(), user.ID)
	}
	return nil
}

// Roles are the console's two; anything else would be stored and never mean anything.
func validRole(role string) bool { return role == "admin" || role == "user" }

var errRole = protocolErrors.ScimError{ScimType: protocolErrors.ScimTypeInvalidValue, Detail: `roles must be "admin" or "user"`, Status: http.StatusBadRequest}

func applyUserValues(user *store.User, values map[string]interface{}) {
	for key, value := range values {
		applyUserValue(user, strings.ToLower(key), value)
	}
}
func applyUserValue(user *store.User, path string, value interface{}) {
	switch path {
	case "active":
		if active, ok := value.(bool); ok {
			if active {
				user.Status = "active"
			} else {
				user.Status = "inactive"
			}
		}
	case "displayname":
		if v, ok := value.(string); ok {
			user.DisplayName = v
		}
	case "username":
		if v, ok := value.(string); ok {
			user.Username = v
		}
	case "roles", "role":
		if v := primaryValue(value); v != "" {
			user.Role = v
		}
	case "emails":
		user.Email = primaryValue(value)
	}
}

func userResource(user *store.User) protocol.Resource {
	attrs := protocol.ResourceAttributes{"userName": user.Username, "displayName": user.DisplayName, "active": user.Status == "active"}
	if user.Email != "" {
		attrs["emails"] = []interface{}{map[string]interface{}{"value": user.Email, "type": "work", "primary": true}}
	}
	if user.Role != "" {
		attrs["roles"] = []interface{}{map[string]interface{}{"value": user.Role, "primary": true}}
	}
	return protocol.Resource{ID: user.ID, ExternalID: optional.NewString(user.SSOSubject), Attributes: attrs, Meta: protocol.Meta{Created: &user.CreatedAt, LastModified: &user.UpdatedAt}}
}

type groupResourceHandler struct{ store store.Store }

func (h *groupResourceHandler) Create(r *http.Request, attrs protocol.ResourceAttributes) (protocol.Resource, error) {
	if err := h.checkMembers(r, memberValues(attrs["members"])); err != nil {
		return protocol.Resource{}, err
	}
	group := &store.Group{ID: "grp_" + crypto.RandomHex(12), DisplayName: stringValue(attrs, "displayName", ""), ExternalID: stringValue(attrs, "externalId", "")}
	if err := h.store.Groups().CreateGroup(r.Context(), group); err != nil {
		return protocol.Resource{}, scimStoreError(err, group.ID)
	}
	if err := h.replaceMembers(r, group.ID, nil, memberValues(attrs["members"])); err != nil {
		return protocol.Resource{}, err
	}
	group.Members = memberValues(attrs["members"])
	return groupResource(group), nil
}
func (h *groupResourceHandler) Get(r *http.Request, id string) (protocol.Resource, error) {
	group, err := h.store.Groups().GetGroupByID(r.Context(), id)
	if err != nil {
		return protocol.Resource{}, scimStoreError(err, id)
	}
	return groupResource(group), nil
}
func (h *groupResourceHandler) GetAll(r *http.Request, params protocol.ListRequestParams) (protocol.Page, error) {
	groups, total, err := h.store.Groups().ListGroups(r.Context(), params.StartIndex-1, params.Count)
	if err != nil {
		return protocol.Page{}, scimStoreError(err, "")
	}
	resources := make([]protocol.Resource, 0, len(groups))
	for _, group := range groups {
		resources = append(resources, groupResource(group))
	}
	return protocol.Page{TotalResults: total, Resources: resources}, nil
}
func (h *groupResourceHandler) Replace(r *http.Request, id string, attrs protocol.ResourceAttributes) (protocol.Resource, error) {
	group, err := h.store.Groups().GetGroupByID(r.Context(), id)
	if err != nil {
		return protocol.Resource{}, scimStoreError(err, id)
	}
	old := group.Members
	if err := h.checkMembers(r, memberValues(attrs["members"])); err != nil {
		return protocol.Resource{}, err
	}
	group.DisplayName = stringValue(attrs, "displayName", group.DisplayName)
	group.ExternalID = stringValue(attrs, "externalId", group.ExternalID)
	group.Members = memberValues(attrs["members"])
	if err := h.store.Groups().UpdateGroup(r.Context(), group); err != nil {
		return protocol.Resource{}, scimStoreError(err, id)
	}
	if err := h.replaceMembers(r, id, old, group.Members); err != nil {
		return protocol.Resource{}, err
	}
	return groupResource(group), nil
}
func (h *groupResourceHandler) Delete(r *http.Request, id string) error {
	return scimStoreError(h.store.Groups().DeleteGroup(r.Context(), id), id)
}
func (h *groupResourceHandler) Patch(r *http.Request, id string, operations []protocol.PatchOperation) (protocol.Resource, error) {
	group, err := h.store.Groups().GetGroupByID(r.Context(), id)
	if err != nil {
		return protocol.Resource{}, scimStoreError(err, id)
	}
	attrs := protocol.ResourceAttributes{"displayName": group.DisplayName, "members": memberMaps(group.Members)}
	for _, op := range operations {
		if op.Path != nil {
			attrs[op.Path.String()] = op.Value
		}
	}
	return h.Replace(r, id, attrs)
}

// checkMembers refuses any member SCIM does not own, so a group cannot reach into another
// directory's accounts.
func (h *groupResourceHandler) checkMembers(r *http.Request, ids []string) error {
	for _, id := range ids {
		user, err := h.store.Users().GetUserByID(r.Context(), id)
		if errors.Is(err, store.ErrNotFound) || (err == nil && user.SSOProvider != "scim") {
			return protocolErrors.ScimError{ScimType: protocolErrors.ScimTypeInvalidValue, Detail: "member " + id + " is not a SCIM-provisioned user", Status: http.StatusBadRequest}
		}
		if err != nil {
			return scimStoreError(err, id)
		}
	}
	return nil
}

func (h *groupResourceHandler) replaceMembers(r *http.Request, groupID string, old, next []string) error {
	for _, id := range old {
		if err := h.store.Groups().RemoveGroupMember(r.Context(), groupID, id); err != nil {
			return scimStoreError(err, id)
		}
	}
	for _, id := range next {
		if err := h.store.Groups().AddGroupMember(r.Context(), groupID, id); err != nil {
			return scimStoreError(err, id)
		}
	}
	return nil
}

func groupResource(group *store.Group) protocol.Resource {
	return protocol.Resource{ID: group.ID, ExternalID: optional.NewString(group.ExternalID), Attributes: protocol.ResourceAttributes{"displayName": group.DisplayName, "members": memberMaps(group.Members)}, Meta: protocol.Meta{Created: &group.CreatedAt, LastModified: &group.UpdatedAt}}
}
func memberMaps(ids []string) []interface{} {
	out := make([]interface{}, 0, len(ids))
	for _, id := range ids {
		out = append(out, map[string]interface{}{"value": id})
	}
	return out
}
func memberValues(value interface{}) []string {
	var out []string
	for _, item := range interfaceSlice(value) {
		if m, ok := item.(map[string]interface{}); ok {
			if v, ok := m["value"].(string); ok && v != "" {
				out = append(out, v)
			}
		}
	}
	return out
}
func primaryValue(value interface{}) string {
	for _, item := range interfaceSlice(value) {
		if m, ok := item.(map[string]interface{}); ok {
			if v, ok := m["value"].(string); ok {
				return v
			}
		}
		if v, ok := item.(string); ok {
			return v
		}
	}
	if v, ok := value.(string); ok {
		return v
	}
	return ""
}
func interfaceSlice(value interface{}) []interface{} {
	if values, ok := value.([]interface{}); ok {
		return values
	}
	return nil
}
func stringValue(attrs protocol.ResourceAttributes, key, fallback string) string {
	if value, ok := attrs[key].(string); ok && value != "" {
		return value
	}
	return fallback
}
func statusFromActive(attrs protocol.ResourceAttributes) string {
	if active, ok := attrs["active"].(bool); ok && !active {
		return "inactive"
	}
	return "active"
}
func scimStoreError(err error, id string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, store.ErrNotFound) {
		return protocolErrors.ScimErrorResourceNotFound(id)
	}
	if errors.Is(err, store.ErrAlreadyExists) {
		return protocolErrors.ScimErrorUniqueness
	}
	var scimErr protocolErrors.ScimError
	if errors.As(err, &scimErr) {
		return err
	}
	// Anything else is a store that did not answer: nothing was written, so the identity
	// provider retries the whole change.
	log.Printf("[SCIM] store error on %s: %v", id, err)
	return errUnavailable
}

// errUnavailable is a 500 to the SCIM library, which allows no other server error on writes;
// unavailableAs503 answers it as 503 with Retry-After, so the identity provider retries.
const unavailableDetail = "The service is temporarily unavailable; try again."

var errUnavailable = protocolErrors.ScimError{Detail: unavailableDetail, Status: http.StatusInternalServerError}

func unavailableAs503(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hw := &holdServerError{ResponseWriter: w}
		next.ServeHTTP(hw, r)
		if !hw.held {
			return
		}
		if bytes.Contains(hw.body.Bytes(), []byte(unavailableDetail)) {
			body, _ := json.Marshal(map[string]any{"schemas": []string{"urn:ietf:params:scim:api:messages:2.0:Error"}, "detail": unavailableDetail, "status": "503"})
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write(body)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write(hw.body.Bytes())
	})
}

// holdServerError passes every answer through except a 500, which it holds for unavailableAs503.
type holdServerError struct {
	http.ResponseWriter
	held, wrote bool
	body        bytes.Buffer
}

func (h *holdServerError) WriteHeader(code int) {
	if h.wrote || h.held {
		return
	}
	if code == http.StatusInternalServerError {
		h.held = true
		return
	}
	h.wrote = true
	h.ResponseWriter.WriteHeader(code)
}

func (h *holdServerError) Write(b []byte) (int, error) {
	if !h.wrote && !h.held {
		h.WriteHeader(http.StatusOK)
	}
	if h.held {
		return h.body.Write(b)
	}
	return h.ResponseWriter.Write(b)
}
