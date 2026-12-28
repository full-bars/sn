package clientauth

// URNETWORK_HOT_RESTART=0 makes every provider start a fresh identity: the
// operator's contract is a new client_id per start, while hot restart on
// keeps the retained identity. LoadOrRegisterClientJwt cannot express the off
// case: it owns retained-custody recovery, and therefore reads and refreshes
// the per-slot credential. This file is the explicit alternative the
// provider's hot-restart-off branch uses, and it never reads that credential.
// A completed fresh registration leaves the slot's custody consistent for the
// identity it registered, so a later retained-custody start adopts it without
// any refusal.

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
)

// Fresh provider creation is intentionally separate from the versioned
// registration operation. The versioned request binds exactly one client per
// key/slot scope on the server, so it can only replay or refuse, never
// allocate the new identity hot restart off promises. The legacy no-client
// creation call is the v33 fresh mint, and the new client becomes the slot's
// adopted custody (an existing-client marker, never a versioned record).
//
// Guard the automatic provide-intent fallback and replacements, not the hot-restart-off
// contract. A legacy allocation keeps no server registration row, so a reply
// that never arrives cannot be reconstructed: the guarded call publishes an
// unresolved-allocation marker before its request, and only a completed refusal
// or a completed mint removes it. An unknown outcome leaves it for the next
// start, which refuses to mint another client for the slot.
func registerFreshClientJwtWithCustody(ctx context.Context, api *sdk.Api, networkPath, clientPath, description string, scope RegistrationScope, allowCreate bool, directory *registrationStore, hooks registrationHooks, guarded bool) (_ string, _ connect.Id, returnErr error) {
	if ctx == nil || api == nil || directory == nil {
		return "", connect.Id{}, errors.New("fresh registration has no operation owner")
	}
	if err := ctx.Err(); err != nil {
		return "", connect.Id{}, err
	}
	endpoint, err := api.NetworkClientRegistrationEndpoint()
	if err != nil {
		return "", connect.Id{}, err
	}
	if err := validateFreshProviderScope(endpoint, scope); err != nil {
		return "", connect.Id{}, err
	}
	// A fresh identity is new client creation: only a caller with explicit
	// creation authority may allocate. Without it the retained identity stays
	// untouched and the operator sees why, instead of a silent allocation or
	// a silent refresh of the identity the switch asked to replace.
	if !allowCreate {
		return "", connect.Id{}, &RegistrationRefusedError{Code: "fresh_identity_requires_explicit_creation"}
	}
	if filepath.Dir(networkPath) != filepath.Dir(clientPath) || filepath.Clean(networkPath) != networkPath || !filepath.IsAbs(networkPath) {
		return "", connect.Id{}, errors.New("fresh registration bootstrap differs from its owned custody directory")
	}
	owner, err := openRegistrationStoreForOwner(clientPath, directory)
	if err != nil {
		return "", connect.Id{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, owner.close()) }()

	// A handoff left by an interrupted fresh registration is adopted here
	// before the older custody beside it is judged: the allocated client must
	// not be lost or allocated again.
	adoption, err := completeFreshRegistrationHandoff(scope, owner, clientPath, hooks)
	if err != nil {
		return "", connect.Id{}, err
	}
	if adoption != nil {
		outcome, outcomeReason := IdentityOutcomeMintedNew, ""
		if hooks.replaceRejected || adoption.replaceRejected {
			outcome, outcomeReason = IdentityOutcomeMintedReplacement, "saved identity rejected"
		}
		hooks.reportIdentity(outcome, outcomeReason)
		api.SetByJwt(adoption.token)
		return adoption.token, adoption.id, nil
	}

	clientName := filepath.Base(clientPath)
	recordName := clientName + ".registration"
	anchorName := recordName + ".started"
	legacyName := recordName + ".existing"
	handoffName := recordName + ".handoff"
	unresolvedName := unresolvedAllocationName(clientName)

	// The retained credential is deliberately not read: refreshing it is the
	// divergence this path exists to remove. The rejection tombstone still is
	// read: a confirmed rejection is sticky in this original custody, and no
	// automatic restart may clear it by allocating a replacement.
	rejection, rejectedErr := owner.read(filepath.Base(rejectionPath(clientPath)))
	if rejectedErr != nil && !errors.Is(rejectedErr, os.ErrNotExist) {
		return "", connect.Id{}, rejectedErr
	}
	if hooks.replaceRejected {
		// A replacement needs a recorded rejection and no credential. Any
		// other state is not the one this call may replace.
		if rejectedErr != nil {
			return "", connect.Id{}, &RegistrationRefusedError{Code: "replacement_without_rejection"}
		}
		if _, err := owner.read(clientName); err == nil {
			return "", connect.Id{}, &RegistrationRefusedError{Code: "replacement_with_credential"}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", connect.Id{}, err
		}
	}
	// Whether the slot already held a saved identity decides what a completed
	// mint reports: a first start or a replacement of identity it could not
	// present. The marker is read before the mint can overwrite it.
	_, legacyErr := owner.read(legacyName)
	if legacyErr != nil && !errors.Is(legacyErr, os.ErrNotExist) {
		return "", connect.Id{}, legacyErr
	}
	raw, err := owner.read(filepath.Base(networkPath))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", connect.Id{}, &RegistrationRefusedError{Code: "network_authentication_missing"}
		}
		return "", connect.Id{}, err
	}
	bootstrap := strings.TrimSpace(string(raw))
	if bootstrap == "" {
		return "", connect.Id{}, errors.New("network sign-in credential is empty")
	}
	bootstrapIdentity, err := registrationIdentity(bootstrap)
	if err != nil || !validRegistrationIdentityId(bootstrapIdentity.NetworkId) || !validRegistrationIdentityId(bootstrapIdentity.UserId) || bootstrapIdentity.clientId != "" || bootstrapIdentity.deviceId != "" {
		return "", connect.Id{}, errors.New("registration bootstrap does not name a network principal")
	}
	api.SetByJwt(bootstrap)
	if err := owner.check(); err != nil {
		return "", connect.Id{}, err
	}
	if !hooks.replaceRejected && rejectedErr == nil {
		restored, restoredId, ok, err := recoverInterruptedReplacement(owner, clientPath, scope, bootstrapIdentity, rejection)
		if err != nil {
			return "", connect.Id{}, err
		}
		if !ok {
			return "", connect.Id{}, &RegistrationRefusedError{Code: "client_revoked"}
		}
		api.SetByJwt(restored)
		return restored, restoredId, nil
	}
	// A previous request may have allocated a client without returning its
	// credential. A new turn must not start another operation in that case.
	if hooks.replaceRejected {
		guarded = true
		if _, err := owner.read(unresolvedName); err == nil {
			return "", connect.Id{}, &RegistrationRefusedError{Code: "client_allocation_unresolved"}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", connect.Id{}, err
		}
	}
	// The legacy route allocates a new client on every call, which is the only
	// route that can: the versioned scope already owns one client. Provide
	// intent matches the v33 fresh mint and keeps a provider install exempt
	// from the concurrent top-level client limit, which per-restart fresh
	// identities would otherwise spend.
	if hooks.replaceRejected {
		if hooks.beforeReplace == nil {
			return "", connect.Id{}, ErrRemovalNotConfirmed
		}
		restored, err := hooks.beforeReplace(bootstrap, rejection)
		if err != nil {
			return "", connect.Id{}, err
		}
		if restored != "" {
			id, err := ClientIdFromJwt(restored)
			if err != nil {
				return "", connect.Id{}, err
			}
			if err := owner.write(clientName, []byte(restored)); err != nil {
				return "", connect.Id{}, err
			}
			if err := owner.remove(filepath.Base(rejectionPath(clientPath))); err != nil {
				return "", connect.Id{}, err
			}
			api.SetByJwt(restored)
			return restored, id, nil
		}
	}
	// A legacy allocation keeps no server registration row: a reply that never
	// arrives cannot be reconstructed, so the unresolved state is durable
	// before the request. Only an answer that proves nothing was allocated, or
	// a completed mint that publishes its custody below, removes it.
	if guarded {
		if err := owner.write(unresolvedName, []byte("unresolved")); err != nil {
			return "", connect.Id{}, err
		}
	}
	result, err := api.AuthNetworkClientSyncWithContext(ctx, &sdk.AuthNetworkClientArgs{
		DeviceDescription: description,
		DeviceSpec:        "",
		ProvideIntent:     true,
	})
	if err != nil {
		// the request carried the bootstrap: a 401 rejects the network sign-in
		rejection := networkCredentialRejection(err)
		var limited *connect.HttpRateLimitedError
		var status *connect.HttpStatusError
		rateLimited := errors.As(err, &limited) || errors.As(err, &status) && status.StatusCode == 429
		if guarded && (IsNetworkCredentialRejected(rejection) || rateLimited) {
			// The server answered the request it received, so the create never
			// ran and the marker has nothing to protect.
			if clearErr := owner.remove(unresolvedName); clearErr != nil {
				return "", connect.Id{}, errors.Join(rejection, clearErr)
			}
		}
		return "", connect.Id{}, rejection
	}
	if result == nil {
		return "", connect.Id{}, errors.New("fresh registration returned a null client result")
	}
	if result.Error != nil {
		code := "authentication_refused"
		if result.Error.ClientLimitExceeded {
			code = "client_limit"
		}
		refused := &RegistrationRefusedError{Code: code, Message: result.Error.Message}
		if guarded {
			// A completed refusal allocated nothing, so the next start may try
			// the fallback again.
			if clearErr := owner.remove(unresolvedName); clearErr != nil {
				return "", connect.Id{}, errors.Join(refused, clearErr)
			}
		}
		return "", connect.Id{}, refused
	}
	if result.ByClientJwt == "" {
		return "", connect.Id{}, errors.New("fresh registration returned an empty client JWT")
	}
	fresh, err := registrationIdentity(result.ByClientJwt)
	if err != nil || !validRegistrationIdentityId(fresh.clientId) || !validRegistrationIdentityId(fresh.deviceId) {
		return "", connect.Id{}, &RegistrationResponseIdentityError{}
	}
	// The reply must not switch the session to another client or principal
	// than the one the bootstrap selected, and its own client id (when sent)
	// must agree with the credential it issued.
	if result.ClientId != nil && result.ClientId.String() != fresh.clientId || !fresh.registrationPrincipal.equal(bootstrapIdentity.registrationPrincipal) {
		return "", connect.Id{}, &RegistrationResponseIdentityError{}
	}

	// The completed allocation precedes custody reconciliation. A crash before
	// the first removal leaves the original record and credential exactly as a
	// retained-custody start expects.
	//
	// The handoff record is written first and removed last: it carries the
	// allocated client through every custody write below, so an interruption
	// at any point is finished by the next attempt adopting this client, never
	// by allocating another.
	handoff := freshRegistrationHandoff{Schema: freshRegistrationHandoffSchema, Scope: scope, ReplaceRejected: hooks.replaceRejected, ByClientJwt: result.ByClientJwt}
	handoffRaw, err := json.Marshal(handoff)
	if err != nil {
		return "", connect.Id{}, err
	}
	if err := owner.write(handoffName, handoffRaw); err != nil {
		return "", connect.Id{}, err
	}
	if err := hooks.freshStep("handoff"); err != nil {
		return "", connect.Id{}, err
	}
	// The abandoned versioned registration and its anchor are removed first:
	// the new identity is adopted custody (the server has no versioned
	// operation for it), and a record can never coexist with the
	// existing-client custody published below ("registration has both
	// original creation and existing-client custody"), neither now nor after
	// the next write is interrupted.
	for _, name := range []string{recordName, anchorName} {
		if err := owner.remove(name); err != nil {
			return "", connect.Id{}, err
		}
	}
	// The credential is installed before its existing-client marker, so an
	// interrupted handoff resumes from the record above with either no
	// credential or the new credential already durable.
	if err := owner.write(clientName, []byte(result.ByClientJwt)); err != nil {
		return "", connect.Id{}, err
	}
	if err := hooks.freshStep("credential"); err != nil {
		return "", connect.Id{}, err
	}
	marker, err := existingClientCustodyMarker(scope, fresh)
	if err != nil {
		return "", connect.Id{}, err
	}
	if err := owner.write(legacyName, marker); err != nil {
		return "", connect.Id{}, err
	}
	if err := hooks.freshStep("marker"); err != nil {
		return "", connect.Id{}, err
	}
	// The tombstone goes last before the record clears: an interrupted
	// replacement is finished from the handoff record.
	if hooks.replaceRejected {
		if err := owner.remove(filepath.Base(rejectionPath(clientPath))); err != nil {
			return "", connect.Id{}, err
		}
		if err := hooks.freshStep("tombstone"); err != nil {
			return "", connect.Id{}, err
		}
	}
	api.SetByJwt(result.ByClientJwt)
	if guarded {
		// The mint is complete and its custody is published: the next start
		// adopts this credential instead of minting, so the unresolved state
		// is spent.
		if err := owner.remove(unresolvedName); err != nil {
			return "", connect.Id{}, err
		}
		if err := hooks.freshStep("allocation"); err != nil {
			return "", connect.Id{}, err
		}
	}
	if err := owner.remove(handoffName); err != nil {
		return "", connect.Id{}, err
	}
	id, err := connect.ParseId(fresh.clientId)
	if err != nil {
		return "", connect.Id{}, &RegistrationResponseIdentityError{}
	}
	outcome := IdentityOutcomeMintedNew
	outcomeReason := ""
	if hooks.replaceRejected || legacyErr == nil || hooks.decision != nil && hooks.decision.replacedSavedIdentity {
		outcome, outcomeReason = IdentityOutcomeMintedReplacement, "saved identity missing"
		if hooks.replaceRejected {
			outcomeReason = "saved identity rejected"
		}
	}
	hooks.reportIdentity(outcome, outcomeReason)
	return result.ByClientJwt, id, nil
}

// recoverInterruptedReplacement finishes a replacement that wrote its
// credential and existing-client marker but failed to remove the old
// rejection tombstone. A matching marker alone does not prove the replacement
// completed: the rejected credential carries its own matching marker too, so
// the tombstone must name a different client than the credential on disk. An
// unreadable tombstone, or one naming this client, stays refused. It returns
// ok only for a valid credential of the current sign-in principal; the
// tombstone stays until the marker is durable.
func recoverInterruptedReplacement(owner *registrationStore, clientPath string, scope RegistrationScope, bootstrap registrationTokenIdentity, rejection []byte) (string, connect.Id, bool, error) {
	clientName := filepath.Base(clientPath)
	legacyName := clientName + ".registration.existing"
	var proof RemovalProof
	if json.Unmarshal(rejection, &proof) != nil || proof.Damaged || !validRegistrationIdentityId(proof.Client) {
		return "", connect.Id{}, false, nil
	}
	raw, err := owner.read(clientName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", connect.Id{}, false, nil
		}
		return "", connect.Id{}, false, err
	}
	token := strings.TrimSpace(string(raw))
	identity, err := registrationIdentity(token)
	if err != nil || !validRegistrationIdentityId(identity.clientId) || !validRegistrationIdentityId(identity.deviceId) || !identity.registrationPrincipal.equal(bootstrap.registrationPrincipal) {
		return "", connect.Id{}, false, nil
	}
	if proof.Client == identity.clientId || (proof.Network != "" && proof.Network != identity.NetworkId) {
		return "", connect.Id{}, false, nil
	}
	expected, err := existingClientCustodyMarker(scope, identity)
	if err != nil {
		return "", connect.Id{}, false, err
	}
	marker, markerErr := owner.read(legacyName)
	switch {
	case markerErr == nil:
		if !bytes.Equal(marker, expected) {
			return "", connect.Id{}, false, nil
		}
	case errors.Is(markerErr, os.ErrNotExist):
		if err := owner.write(legacyName, expected); err != nil {
			return "", connect.Id{}, false, err
		}
	default:
		return "", connect.Id{}, false, markerErr
	}
	if err := owner.remove(filepath.Base(rejectionPath(clientPath))); err != nil {
		return "", connect.Id{}, false, err
	}
	id, err := connect.ParseId(identity.clientId)
	if err != nil {
		return "", connect.Id{}, false, nil
	}
	return token, id, true, nil
}

// unresolvedAllocationName is the slot side file a guarded legacy mint
// publishes before its request. The legacy route keeps no server registration
// row, so a reply that never arrives leaves no way to reconstruct the client
// it may have allocated; this marker is what stops the next start from minting
// another, and the operator removes it only after checking the network.
func unresolvedAllocationName(clientName string) string {
	return clientName + ".registration.allocation"
}

const freshRegistrationHandoffSchema = "urnetwork-fresh-registration-handoff-v1"

// freshRegistrationHandoff is the durable record of a fresh client whose
// custody handoff was interrupted. It is written before any custody changes
// and removed after all of them.
type freshRegistrationHandoff struct {
	Schema          string            `json:"schema"`
	Scope           RegistrationScope `json:"scope"`
	ReplaceRejected bool              `json:"replace_rejected,omitempty"`
	ByClientJwt     string            `json:"by_client_jwt"`
}

type freshHandoffAdoption struct {
	token           string
	id              connect.Id
	replaceRejected bool
}

// completeFreshRegistrationHandoff finishes an interrupted fresh registration
// from its record and returns the adopted client. It returns nil when there is
// no record. Each step is idempotent and the record is removed last, so a
// crash during completion resumes here instead of allocating another client.
func completeFreshRegistrationHandoff(scope RegistrationScope, owner *registrationStore, clientPath string, hooks registrationHooks) (*freshHandoffAdoption, error) {
	if owner == nil || clientPath == "" {
		return nil, errors.New("fresh registration handoff has no owned custody")
	}
	clientName := filepath.Base(clientPath)
	recordName := clientName + ".registration"
	handoffName := recordName + ".handoff"
	raw, err := owner.read(handoffName)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var handoff freshRegistrationHandoff
	if err := json.Unmarshal(raw, &handoff); err != nil {
		return nil, errors.New("fresh registration handoff is not a valid record")
	}
	handoff.ByClientJwt = strings.TrimSpace(handoff.ByClientJwt)
	if handoff.Schema != freshRegistrationHandoffSchema || handoff.ByClientJwt == "" {
		return nil, errors.New("fresh registration handoff has an invalid record")
	}
	// The handoff belongs to the scope that allocated its client. A different
	// scope is refused before any write or removal, so the pending allocation
	// and the custody beside it stay exactly as they were.
	if handoff.Scope != scope {
		return nil, errors.New("fresh registration handoff differs from its original scope")
	}
	identity, err := registrationIdentity(handoff.ByClientJwt)
	if err != nil || !validRegistrationIdentityId(identity.clientId) || !validRegistrationIdentityId(identity.deviceId) {
		return nil, &RegistrationResponseIdentityError{}
	}
	marker, err := existingClientCustodyMarker(scope, identity)
	if err != nil {
		return nil, err
	}
	if err := owner.write(clientName, []byte(handoff.ByClientJwt)); err != nil {
		return nil, err
	}
	if err := hooks.freshStep("recover-credential"); err != nil {
		return nil, err
	}
	for _, name := range []string{recordName, recordName + ".started"} {
		if err := owner.remove(name); err != nil {
			return nil, err
		}
	}
	if err := hooks.freshStep("recover-record"); err != nil {
		return nil, err
	}
	if err := owner.write(recordName+".existing", marker); err != nil {
		return nil, err
	}
	if err := hooks.freshStep("recover-marker"); err != nil {
		return nil, err
	}
	if handoff.ReplaceRejected {
		if err := owner.remove(filepath.Base(rejectionPath(clientPath))); err != nil {
			return nil, err
		}
		if err := hooks.freshStep("recover-tombstone"); err != nil {
			return nil, err
		}
	}
	if err := owner.remove(unresolvedAllocationName(clientName)); err != nil {
		return nil, err
	}
	if err := hooks.freshStep("recover-allocation"); err != nil {
		return nil, err
	}
	if err := owner.remove(handoffName); err != nil {
		return nil, err
	}
	id, err := connect.ParseId(identity.clientId)
	if err != nil {
		return nil, &RegistrationResponseIdentityError{}
	}
	return &freshHandoffAdoption{token: handoff.ByClientJwt, id: id, replaceRejected: handoff.ReplaceRejected}, nil
}

// The fresh path serves exactly the provider operation; chain, validator and
// deployment authority mixed into its scope is refused before any read or
// request, and the slot naming matches the versioned provider wrapper.
func validateFreshProviderScope(endpoint string, scope RegistrationScope) error {
	if scope.Endpoint != endpoint || scope.ClientRole != "provider-v1" ||
		scope.DeploymentId != "" || scope.ChainId != 0 || scope.GenesisHash != "" || scope.Netuid != 0 || scope.ValidatorId != 0 || scope.OperatorNoId != 0 {
		return errors.New("fresh registration scope differs from its configured API or provider role")
	}
	if scope.ClientSlot != "direct" {
		slot, err := hex.DecodeString(strings.TrimPrefix(scope.ClientSlot, "proxy-sha256:"))
		if err != nil || len(slot) != 32 || scope.ClientSlot != "proxy-sha256:"+hex.EncodeToString(slot) {
			return errors.New("fresh registration service slot is invalid")
		}
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(scope.ClientKey, "0x"))
	if err != nil || len(raw) != 32 || bytes.Equal(raw, make([]byte, 32)) || scope.ClientKey != "0x"+hex.EncodeToString(raw) {
		return errors.New("fresh registration scope has an invalid client key")
	}
	return nil
}
