package client

// Hand-written calls and decoding for bot workload identities. This file is
// NOT generated.
//
// Every workload-identity response (create, list, revoke) carries identities
// as a union discriminated on `status`: an Active variant and a Revoked
// variant. It is decoded the same way as the bot harness union
// (bot_union.go): the fields every variant shares always decode, the raw
// status is kept as found, and only a caller asking for a variant-specific
// view (Active, Revoked) gets an error for a status this client does not
// model. The API can add a status at any time; if decoding failed on it, one
// such identity would break every user still on an older provider.
//
// The variant views are the generated ActiveWorkloadIdentity and
// RevokedWorkloadIdentity, read through the generated union accessors. The
// requests go through the generated raw methods; like the DELETE wrappers in
// delete.go they return the status and raw body. The generated WithResponse
// parsing would hand back the opaque WorkloadIdentity union, and error
// bodies are needed raw for the diagnostics anyway.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// WorkloadIdentityCommon is the set of fields every workload-identity status
// variant carries.
//
// It is written by hand rather than aliased to a generated variant, because
// both generated variants carry a per-variant `status` const, and the Revoked
// one also has `revoked_*`. TestWorkloadIdentityCommonMatchesEveryVariant pins
// it against the generated variants, as TestBotCommonMatchesEveryVariant does
// for bots, so a regeneration that adds or changes a shared field fails the
// test instead of silently going unread.
type WorkloadIdentityCommon struct {
	// WorkloadIdentityID is the identity's UUID.
	WorkloadIdentityID string `json:"workload_identity_id"`
	// BotID is the bot this identity authenticates as.
	BotID string `json:"bot_id"`
	// Issuer is the OIDC issuer URL, stored verbatim.
	Issuer string `json:"issuer"`
	// Subject is the expected `sub` claim.
	Subject string `json:"subject"`
	// Audience is the expected `aud` claim.
	Audience string `json:"audience"`
	// CreatedAt is when the identity was registered.
	CreatedAt time.Time `json:"created_at"`
	// CreatedByUserID is the user who registered it; nil when an API key did.
	CreatedByUserID *string `json:"created_by_user_id"`
	// LastUsedAt is the last successful token exchange with this identity.
	LastUsedAt *time.Time `json:"last_used_at"`
}

// DecodedWorkloadIdentity is a decoded workload identity of any status.
type DecodedWorkloadIdentity struct {
	WorkloadIdentityCommon

	// Status is the raw discriminator. It may be a value this client has no
	// constant for (a status added to the API after this provider shipped);
	// compare it against the WorkloadIdentityStatus* constants, never assume
	// it is one.
	Status WorkloadIdentityStatus `json:"status"`

	// raw is the identity's JSON object, kept for the variant accessors.
	raw json.RawMessage
}

// WorkloadIdentityStatus is the raw `status` discriminator of a workload
// identity. The generated client has one const type per variant; this is the
// open set the decoder keeps, which may hold a status added after this
// provider shipped.
type WorkloadIdentityStatus string

// The statuses this client has a variant for.
const (
	WorkloadIdentityStatusActive  = WorkloadIdentityStatus(ActiveWorkloadIdentityStatusActive)
	WorkloadIdentityStatusRevoked = WorkloadIdentityStatus(RevokedWorkloadIdentityStatusRevoked)
)

// workloadIdentityUnion is the generated WorkloadIdentity union of the two
// variants (create, list and revoke all return it), used only for its
// accessors. DecodedWorkloadIdentity wraps it rather than replacing it because
// the generated type decodes nothing until a variant is asked for.
type workloadIdentityUnion = WorkloadIdentity

// Known reports whether s is a status this client has a variant for.
func (s WorkloadIdentityStatus) Known() bool {
	switch s {
	case WorkloadIdentityStatusActive, WorkloadIdentityStatusRevoked:
		return true
	default:
		return false
	}
}

// WorkloadIdentityVariantError reports that a caller asked for a variant view
// the identity's status does not have, or that this client does not model.
type WorkloadIdentityVariantError struct {
	Status WorkloadIdentityStatus
	Want   WorkloadIdentityStatus
}

func (e *WorkloadIdentityVariantError) Error() string {
	switch {
	case e.Status == "":
		return fmt.Sprintf("the workload identity response has no status, so it cannot be read as %s; "+
			"only the fields every workload identity shares are available", e.Want)
	case e.Status.Known():
		return fmt.Sprintf("the workload identity is %s, not %s", e.Status, e.Want)
	default:
		return fmt.Sprintf("workload identity status %q is not one this provider version models, so it cannot be read as %s; "+
			"only the fields every workload identity shares are available", e.Status, e.Want)
	}
}

// ErrWorkloadIdentityVariant matches every WorkloadIdentityVariantError with
// errors.Is.
var ErrWorkloadIdentityVariant = errors.New("workload identity variant unavailable")

// Is lets errors.Is(err, ErrWorkloadIdentityVariant) match.
func (e *WorkloadIdentityVariantError) Is(target error) bool {
	return target == ErrWorkloadIdentityVariant
}

// union wraps the identity's raw JSON in the generated union.
func (w *DecodedWorkloadIdentity) union() (workloadIdentityUnion, error) {
	var u workloadIdentityUnion
	err := u.UnmarshalJSON(w.raw)
	return u, err
}

// Active returns the Active variant. Any other status, known or not, returns
// a *WorkloadIdentityVariantError. An active identity has no `revoked_*`
// fields at all.
func (w *DecodedWorkloadIdentity) Active() (*ActiveWorkloadIdentity, error) {
	if w.Status != WorkloadIdentityStatusActive {
		return nil, &WorkloadIdentityVariantError{Status: w.Status, Want: WorkloadIdentityStatusActive}
	}
	u, err := w.union()
	if err == nil {
		var out ActiveWorkloadIdentity
		if out, err = u.AsActiveWorkloadIdentity(); err == nil {
			return &out, nil
		}
	}
	return nil, fmt.Errorf("decoding active workload identity %s: %w", w.WorkloadIdentityID, err)
}

// Revoked returns the Revoked variant. Any other status, known or not,
// returns a *WorkloadIdentityVariantError. A revoked identity always carries
// `revoked_at`; one without it is an error rather than a zero time.
func (w *DecodedWorkloadIdentity) Revoked() (*RevokedWorkloadIdentity, error) {
	if w.Status != WorkloadIdentityStatusRevoked {
		return nil, &WorkloadIdentityVariantError{Status: w.Status, Want: WorkloadIdentityStatusRevoked}
	}
	u, err := w.union()
	if err != nil {
		return nil, fmt.Errorf("decoding revoked workload identity %s: %w", w.WorkloadIdentityID, err)
	}
	out, err := u.AsRevokedWorkloadIdentity()
	if err != nil {
		return nil, fmt.Errorf("decoding revoked workload identity %s: %w", w.WorkloadIdentityID, err)
	}
	if out.RevokedAt.IsZero() {
		return nil, fmt.Errorf("the revoked workload identity %s has no revoked_at", w.WorkloadIdentityID)
	}
	return &out, nil
}

// DecodeWorkloadIdentity decodes one workload identity of any status. It
// fails only when raw is not a JSON object carrying the shared identity
// (`workload_identity_id`, `bot_id`): a success status does not make `null`,
// `{}` or a problem object an identity, and decoding one to a zero value
// would let a refresh overwrite state with empty strings. `status` is
// deliberately not required.
func DecodeWorkloadIdentity(raw []byte) (*DecodedWorkloadIdentity, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("decoding workload identity: not a JSON object")
	}
	var w DecodedWorkloadIdentity
	if err := json.Unmarshal(trimmed, &w); err != nil {
		return nil, fmt.Errorf("decoding workload identity: %w", err)
	}
	if w.WorkloadIdentityID == "" || w.BotID == "" {
		return nil, errors.New("decoding workload identity: no `workload_identity_id` and `bot_id`, so it is not a workload identity")
	}
	w.raw = append(json.RawMessage(nil), trimmed...)
	return &w, nil
}

// DecodeWorkloadIdentities decodes a JSON array of workload identities.
func DecodeWorkloadIdentities(raw []byte) ([]DecodedWorkloadIdentity, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errors.New("decoding workload identities: not a JSON array")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, fmt.Errorf("decoding workload identities: %w", err)
	}
	out := make([]DecodedWorkloadIdentity, 0, len(items))
	for i, item := range items {
		w, err := DecodeWorkloadIdentity(item)
		if err != nil {
			return nil, fmt.Errorf("item %d: %w", i, err)
		}
		out = append(out, *w)
	}
	return out, nil
}

// CreateBotWorkloadIdentities registers identities in one all-or-nothing
// batch. On 201 it returns the decoded identities. Any other status comes back
// with its raw body and no error, so the caller can turn the API's problem
// into a diagnostic. err is non-nil for transport failures and for a 201 whose
// body is not a list of identities.
func (c *ClientWithResponses) CreateBotWorkloadIdentities(
	ctx context.Context, orgID string, identities []WorkloadIdentityInput,
) ([]DecodedWorkloadIdentity, int, []byte, error) {
	status, body, err := deleteStatus(c.CreateBotWorkloadIdentitiesV1OrgsOrgIdBotWorkloadIdentitiesPost(ctx, orgID,
		WorkloadIdentityCreateRequest{Identities: identities}))
	if err != nil || status != http.StatusCreated {
		return nil, status, body, err
	}
	out, err := DecodeWorkloadIdentities(body)
	return out, status, body, err
}

// ListBotWorkloadIdentitiesByID lists the identities with the given ids. The
// API leaves revoked identities out unless includeRevoked is set, and it only
// shows identities of bots the caller can use. Only the first page is read:
// a caller asking for a handful of ids never needs a second one.
func (c *ClientWithResponses) ListBotWorkloadIdentitiesByID(
	ctx context.Context, orgID string, ids []string, includeRevoked bool,
) ([]DecodedWorkloadIdentity, int, []byte, error) {
	// The API requires a non-empty filter (min_length=1), and an empty one
	// would otherwise list every identity the caller can see.
	if len(ids) == 0 {
		return nil, 0, nil, errors.New("listing workload identities by id needs at least one id")
	}
	params := &ListBotWorkloadIdentitiesV1OrgsOrgIdBotWorkloadIdentitiesGetParams{Ids: &ids}
	if includeRevoked {
		params.IncludeRevoked = &includeRevoked
	}
	status, body, err := deleteStatus(c.ListBotWorkloadIdentitiesV1OrgsOrgIdBotWorkloadIdentitiesGet(ctx, orgID, params))
	if err != nil || status != http.StatusOK {
		return nil, status, body, err
	}
	var page struct {
		Items json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, status, body, fmt.Errorf("decoding workload identity list: %w", err)
	}
	if len(page.Items) == 0 {
		return nil, status, body, errors.New("decoding workload identity list: the response has no `items`")
	}
	out, err := DecodeWorkloadIdentities(page.Items)
	return out, status, body, err
}

// RevokeBotWorkloadIdentities revokes workload identities by id, returning the
// HTTP status and raw body without body parsing. It is a POST rather than a
// DELETE because revocation is soft: the API keeps the identity, as revoked,
// for history and audit. 200 on success, including for an id that was already
// revoked. The call is all or none: if any id is not a workload identity in
// the org, nothing is revoked and it returns 404, which a caller revoking a
// single id treats as already gone.
func (c *ClientWithResponses) RevokeBotWorkloadIdentities(ctx context.Context, orgID string, ids []string) (int, []byte, error) {
	return deleteStatus(c.RevokeBotWorkloadIdentitiesV1OrgsOrgIdBotWorkloadIdentitiesRevokePost(ctx, orgID,
		WorkloadIdentityRevokeRequest{Ids: ids}))
}
