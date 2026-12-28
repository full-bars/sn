package clientauth

// Registration is an immutable operation before its first request, then an
// exact server-issued identity before credential installation. Restart never
// guesses a legacy client ID or creates a second operation to clear an error.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
)

const registrationRecordSchema = "urnetwork-durable-client-registration-v1"

// An operator's deployment or an explicit service role, together with
// client-key ownership, selects the operation. No whole config hash, executable,
// token bytes, token timestamp or mutable policy does. Service fields are
// omitted for historical validator scopes, preserving their canonical bytes.
type RegistrationScope struct {
	Endpoint     string `json:"endpoint"`
	DeploymentId string `json:"deployment_id"`
	ChainId      uint64 `json:"chain_id"`
	GenesisHash  string `json:"genesis_hash"`
	Netuid       uint16 `json:"netuid"`
	ValidatorId  uint64 `json:"validator_id"`
	OperatorNoId uint64 `json:"operator_no_id"`
	ClientKey    string `json:"client_key"`
	ClientRole   string `json:"client_role,omitempty"`
	ClientSlot   string `json:"client_slot,omitempty"`
}

// Application refusals require operator/configuration recovery. Keeping their
// closed code observable never grants replacement registration authority.
// ExpectedClientId names the client a caller required when the refusal is about
// an identity this custody could not present; it is empty otherwise.
// Message is the server's own sentence for the refusal when it sent one. It
// names which limit was reached (a plan's concurrent clients, or the network's
// client allowance), which the closed code alone cannot say, and it is never a
// credential. It stays out of Error() so the closed code remains the stable
// part of the message.
type RegistrationRefusedError struct {
	Code             string
	ExpectedClientId string
	Message          string
}

func (self *RegistrationRefusedError) Error() string {
	if self.ExpectedClientId != "" {
		return "client registration requires recovery: " + self.Code + " (expected client " + self.ExpectedClientId + ")"
	}
	return "client registration requires recovery: " + self.Code
}

// IsClientLimitRefused reports whether the server refused the registration
// because the network has no room for another client. The refusal allocates
// nothing, so it carries no bound identity.
func IsClientLimitRefused(err error) bool {
	var refused *RegistrationRefusedError
	return errors.As(err, &refused) && refused.Code == "client_limit"
}

// IsClientAllocationUnresolved reports whether an earlier provide-intent
// fallback allocation for this slot never returned an answer. The legacy route
// keeps no server registration row, so a client may already exist on the
// network that this custody cannot present; no automatic start may mint a
// second one. Only the operator clears the marker, after checking the network.
func IsClientAllocationUnresolved(err error) bool {
	var refused *RegistrationRefusedError
	return errors.As(err, &refused) && refused.Code == "client_allocation_unresolved"
}

// RegistrationRefusalMessage returns the server's own sentence for a
// registration refusal, or "" when it did not send one.
func RegistrationRefusalMessage(err error) string {
	var refused *RegistrationRefusedError
	if errors.As(err, &refused) {
		return refused.Message
	}
	return ""
}

// RetainedClientIdentity is a caller's demand that this attempt present one
// client it recorded elsewhere, such as a capture launch's profile. Such a
// caller has no creation authority, and a durable operation it did not record
// would end in custody the caller must not receive: one with no bound client
// would submit as a new allocation, and one bound to another client would
// complete as that other client. The attempt refuses both before its request
// and names the required client. A zero ClientId is no expectation: it refuses
// only an operation that has bound nothing, and otherwise presents the client
// this slot already owns.
type RetainedClientIdentity struct {
	ClientId connect.Id
}

// retainedClientRefusal refuses custody that names a client other than the one
// this caller recorded, before a marker write or refresh can present it. A zero
// recorded client asserts no expectation, so the slot's own identity is used.
func retainedClientRefusal(retained *RetainedClientIdentity, clientId string) *RegistrationRefusedError {
	if retained == nil || retained.ClientId == (connect.Id{}) || clientId == retained.ClientId.String() {
		return nil
	}
	return &RegistrationRefusedError{Code: "retained_client_mismatch", ExpectedClientId: retained.ClientId.String()}
}

// A retained token is custody, not evidence that a currently unreachable API
// still authorizes it. Native recovery remains independent of this readiness.
type RegistrationRefreshUnavailableError struct{ cause error }

func (self *RegistrationRefreshUnavailableError) Error() string {
	return "original client refresh remains unavailable"
}
func (self *RegistrationRefreshUnavailableError) Unwrap() error { return self.cause }

// IsRegistrationRefreshUnavailable reports whether err is a retryable
// unavailable read: the API was never reached, so the saved identity has not
// been refused and no permanent decision may be based on it.
func IsRegistrationRefreshUnavailable(err error) bool {
	var unavailable *RegistrationRefreshUnavailableError
	return errors.As(err, &unavailable)
}

// NewRegistrationRefreshUnavailableError wraps the leaf read failure. The
// cause is kept for classification: a server status means the API answered,
// a network error means it was never reached.
func NewRegistrationRefreshUnavailableError(cause error) error {
	return &RegistrationRefreshUnavailableError{cause: cause}
}

// IsRegistrationDisabled reports whether err is the refusal a caller with
// creation switched off receives. It is an operator decision, so it carries its
// own single line and no custody event.
func IsRegistrationDisabled(err error) bool {
	var refused *RegistrationRefusedError
	return errors.As(err, &refused) && refused.Code == "client_registration_disabled"
}

// Only a completed remote reply can produce this cause. Local registration or
// credential custody failures retain their original hard errors separately.
type RegistrationResponseIdentityError struct{}

func (self *RegistrationResponseIdentityError) Error() string {
	return "client response changed its original owned identity"
}

type registrationRecord struct {
	Schema    string                        `json:"schema"`
	Scope     RegistrationScope             `json:"scope"`
	Principal registrationPrincipal         `json:"principal"`
	Request   sdk.RegisterNetworkClientArgs `json:"request"`
	ClientId  string                        `json:"client_id,omitempty"`
	DeviceId  string                        `json:"device_id,omitempty"`
}

// The existing-client custody marker has exactly one shape: both the adoption
// of observed custody and a completed fresh registration publish it, and the
// retained-custody path compares the same bytes.
func existingClientCustodyMarker(scope RegistrationScope, identity registrationTokenIdentity) ([]byte, error) {
	return json.Marshal(struct {
		Schema    string                `json:"schema"`
		Scope     RegistrationScope     `json:"scope"`
		Principal registrationPrincipal `json:"principal"`
		ClientId  string                `json:"client_id"`
		DeviceId  string                `json:"device_id"`
	}{Schema: "urnetwork-existing-client-v1", Scope: scope, Principal: identity.registrationPrincipal, ClientId: identity.clientId, DeviceId: identity.deviceId})
}

// Test hooks can fail only after actual durable ownership boundaries. They do
// not replace a read, write, identity validation, server allocation or fsync.
type registrationHooks struct {
	// replaceRejected lets the fresh mint replace a tombstoned client.
	replaceRejected bool
	beforeReplace   ReplacementCheck
	afterRequest    func() error
	afterBinding    func() error
	// afterFreshStep lets tests stop a fresh handoff after a named durable step.
	afterFreshStep func(string) error
	// identity receives this attempt's decision about the slot's client
	// identity. Nil is silent, which is what every caller that does not report
	// identity health wants.
	identity IdentityObserver
	// decision carries the retained path's identity decision to the automatic
	// fallback that finishes the same refused attempt. The retained path
	// removes a saved identity's marker before its request, so the fallback can
	// no longer read what the attempt already decided.
	decision *registrationDecision
}

// registrationDecision is one attempt's identity verdict, recorded where the
// retained path decides it so a fallback mint reports the same outcome.
type registrationDecision struct {
	replacedSavedIdentity bool
}

// reportIdentity tells the caller's observer how this attempt obtained the
// identity. Exactly one outcome is reported per attempt, from the branch that
// decided it.
func (self registrationHooks) reportIdentity(outcome IdentityOutcome, reason string) {
	if self.identity != nil {
		self.identity(outcome, reason)
	}
}

func (self registrationHooks) freshStep(step string) error {
	if self.afterFreshStep == nil {
		return nil
	}
	return self.afterFreshStep(step)
}

// Callers authorize creation only for independently known new work. Retained
// deployments or provider slots with lost legacy credentials need recovery;
// this flag cannot clear their original operation or identity markers.
func LoadOrRegisterClientJwt(ctx context.Context, api *sdk.Api, networkPath, clientPath, description string, scope RegistrationScope, allowCreate bool) (string, connect.Id, error) {
	return loadOrRegisterClientJwt(ctx, api, networkPath, clientPath, description, scope, allowCreate, registrationHooks{})
}

func loadOrRegisterClientJwt(ctx context.Context, api *sdk.Api, networkPath, clientPath, description string, scope RegistrationScope, allowCreate bool, hooks registrationHooks) (_ string, _ connect.Id, returnErr error) {
	return loadOrRegisterClientJwtInDirectory(ctx, api, networkPath, clientPath, description, scope, allowCreate, nil, hooks, nil)
}

// A provider supplies its key owner's physical directory. Historical callers
// retain their existing independent custody through the nil-directory wrapper.
//
// A provider install whose durable registration is refused for the network's
// client allowance falls back to the legacy provide-intent mint. The versioned
// request has a closed field set (the server rejects anything else), so it
// cannot declare provide intent, and the server therefore judges the install as
// an ordinary device. A provider install is exempt from both the top-level
// client cap and the concurrent creation gate when it declares intent
// (server model/network_client_model.go), which is what every 3.23-derived
// provider already sends. The refusal binds nothing — the server allocated no
// client — so creating through the exempt route cannot produce a second client
// for the slot. Only a provider slot with creation authority and no retained
// identity may take this route; every other refusal stays with its caller.
func loadOrRegisterClientJwtInDirectory(ctx context.Context, api *sdk.Api, networkPath, clientPath, description string, scope RegistrationScope, allowCreate bool, retained *RetainedClientIdentity, hooks registrationHooks, directory *registrationStore) (_ string, _ connect.Id, returnErr error) {
	decision := &registrationDecision{}
	hooks.decision = decision
	token, id, err := loadOrRegisterClientJwtWithCustody(ctx, api, networkPath, clientPath, description, scope, allowCreate, retained, hooks, directory, nil)
	if err == nil || directory == nil || retained != nil || !allowCreate || scope.ClientRole != "provider-v1" || !IsClientLimitRefused(err) {
		return token, id, err
	}
	return registerFreshClientJwtWithCustody(ctx, api, networkPath, clientPath, description, scope, allowCreate, directory, hooks, true)
}

// Measurement custody may borrow its separately owned, read-only bootstrap
// directory. The reader is opened only for an already retained operation;
// provider and production-validator wrappers keep their original boundaries.
func loadOrRegisterClientJwtWithCustody(ctx context.Context, api *sdk.Api, networkPath, clientPath, description string, scope RegistrationScope, allowCreate bool, retained *RetainedClientIdentity, hooks registrationHooks, directory *registrationStore, bootstrapOwner func() (*registrationStore, error)) (_ string, _ connect.Id, returnErr error) {
	if ctx == nil || api == nil {
		return "", connect.Id{}, errors.New("registration has no operation owner")
	}
	if err := ctx.Err(); err != nil {
		return "", connect.Id{}, err
	}
	endpoint, err := api.NetworkClientRegistrationEndpoint()
	if err != nil {
		return "", connect.Id{}, err
	}
	if scope.Endpoint != endpoint {
		return "", connect.Id{}, errors.New("registration scope differs from its configured API or deployment")
	}
	// Measurement creation is only a provisioned owner's call, in a directory
	// whose provisioning marker names this exact client key.
	measurementCreate := allowCreate && scope.ClientRole == "validator-measurement-v1" && measurementProvisioningAuthorized(directory, scope)
	values := []string{scope.ClientKey}
	if scope.ClientRole == "" {
		if scope.ClientSlot != "" || scope.DeploymentId == "" || scope.ChainId == 0 || scope.Netuid == 0 || scope.OperatorNoId == 0 || scope.ValidatorId == 0 {
			return "", connect.Id{}, errors.New("registration scope differs from its configured API or deployment")
		}
		values = append(values, scope.GenesisHash)
	} else {
		if (scope.ClientRole != "provider-v1" && scope.ClientRole != "validator-measurement-v1") ||
			scope.DeploymentId != "" || scope.ChainId != 0 || scope.GenesisHash != "" || scope.Netuid != 0 || scope.ValidatorId != 0 || scope.OperatorNoId != 0 {
			return "", connect.Id{}, errors.New("registration service role is unsupported or mixed with chain authority")
		}
		if scope.ClientRole == "validator-measurement-v1" && (scope.ClientSlot != "direct" || allowCreate && !measurementCreate) {
			return "", connect.Id{}, errors.New("measurement registration requires its retained direct operation")
		}
		if scope.ClientSlot != "direct" {
			slot, err := hex.DecodeString(strings.TrimPrefix(scope.ClientSlot, "proxy-sha256:"))
			if err != nil || len(slot) != 32 || scope.ClientSlot != "proxy-sha256:"+hex.EncodeToString(slot) {
				return "", connect.Id{}, errors.New("registration service slot is invalid")
			}
		}
	}
	for _, value := range values {
		raw, err := hex.DecodeString(strings.TrimPrefix(value, "0x"))
		if err != nil || len(raw) != 32 || bytes.Equal(raw, make([]byte, 32)) || value != "0x"+hex.EncodeToString(raw) {
			return "", connect.Id{}, errors.New("registration scope has an invalid genesis or client key")
		}
	}
	if bootstrapOwner != nil && (directory == nil || scope.ClientRole != "validator-measurement-v1" || allowCreate && !measurementCreate) {
		return "", connect.Id{}, errors.New("separate bootstrap custody is restricted to retained measurement work")
	}
	var owner *registrationStore
	if directory == nil {
		owner, err = openRegistrationStore(clientPath)
	} else {
		if (bootstrapOwner == nil && filepath.Dir(networkPath) != filepath.Dir(clientPath)) || filepath.Clean(networkPath) != networkPath || !filepath.IsAbs(networkPath) {
			return "", connect.Id{}, errors.New("service bootstrap differs from its owned custody directory")
		}
		owner, err = openRegistrationStoreForOwner(clientPath, directory)
	}
	if err != nil {
		return "", connect.Id{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, owner.close()) }()
	// A fresh registration interrupted during its custody handoff is finished
	// from its record before this attempt reads the older custody beside it.
	if _, err := completeFreshRegistrationHandoff(scope, owner, clientPath, hooks); err != nil {
		return "", connect.Id{}, err
	}
	readToken := ReadToken
	clearRejected := func() error { return clearRejection(clientPath) }
	markRejected := func() error { return MarkRejected(clientPath, networkPath) }
	var bootstrapStore *registrationStore
	if directory != nil {
		readToken = func(path string) (string, error) {
			reader := owner
			if path == networkPath && bootstrapOwner != nil {
				var err error
				bootstrapStore, err = bootstrapOwner()
				if err != nil {
					return "", err
				}
				reader = bootstrapStore
			} else if filepath.Dir(path) != filepath.Dir(clientPath) {
				return "", errors.New("provider credential read escaped its owned directory")
			}
			raw, err := reader.read(filepath.Base(path))
			if err != nil {
				return "", err
			}
			value := strings.TrimSpace(string(raw))
			if value == "" {
				return "", errors.New("provider credential is empty")
			}
			return value, nil
		}
		clearRejected = func() error { return owner.remove(filepath.Base(rejectionPath(clientPath))) }
		markRejected = func() error {
			// the check reads the file itself, and the registration lock
			// held here keeps another process from replacing it
			confirmed, err := confirmRemovalContext(ctx, clientPath)
			if err != nil {
				return err
			}
			if err := owner.write(filepath.Base(rejectionPath(clientPath)), removalMarker(confirmed, "blocked", "")); err != nil {
				return err
			}
			return owner.remove(filepath.Base(clientPath))
		}
	}
	clientName, recordName := filepath.Base(clientPath), filepath.Base(clientPath)+".registration"
	anchorName := recordName + ".started"
	legacyName := recordName + ".existing"
	var record *registrationRecord
	raw, err := owner.read(recordName)
	if err == nil {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&record); err != nil {
			return "", connect.Id{}, fmt.Errorf("decode original registration: %w", err)
		}
		if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
			return "", connect.Id{}, errors.New("original registration has trailing bytes")
		}
		if err := validateRegistrationRecord(record, scope, description); err != nil {
			return "", connect.Id{}, err
		}
		canonical, err := json.Marshal(record)
		if err != nil || !bytes.Equal(canonical, raw) {
			return "", connect.Id{}, errors.New("original registration is not its canonical unambiguous encoding")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", connect.Id{}, err
	}
	anchor, anchorErr := owner.read(anchorName)
	if anchorErr == nil {
		if record == nil {
			return "", connect.Id{}, &RegistrationRefusedError{Code: "registration_custody_missing_after_send"}
		}
		matches, err := registrationOperationAnchorMatches(record, anchor)
		if err != nil || !matches {
			return "", connect.Id{}, errors.New("registration request differs from its durable first-send anchor")
		}
	} else if !errors.Is(anchorErr, os.ErrNotExist) {
		return "", connect.Id{}, anchorErr
	}
	// The existing-client marker is read before the slot's credential, through
	// the store's held lock. A writer publishes the credential and then its
	// marker, so this order can only ever observe a marker whose credential is
	// already visible; the reverse order can pair a newer marker with the older
	// credential read before it.
	legacy, legacyErr := owner.read(legacyName)
	if legacyErr != nil && !errors.Is(legacyErr, os.ErrNotExist) {
		return "", connect.Id{}, legacyErr
	}
	if record != nil && legacyErr == nil {
		return "", connect.Id{}, errors.New("registration has both original creation and existing-client custody")
	}
	if raw, err := owner.read(clientName); err == nil {
		token := strings.TrimSpace(string(raw))
		if record != nil {
			if err := validateRegistrationCredential(record, token, record.ClientId, record.DeviceId); err != nil {
				return "", connect.Id{}, err
			}
			// The credential and its record agree with each other, but a caller
			// that recorded another client must not refresh or present them.
			if refused := retainedClientRefusal(retained, record.ClientId); refused != nil {
				return "", connect.Id{}, refused
			}
		} else {
			identity, err := registrationIdentity(token)
			if err != nil || !validRegistrationIdentityId(identity.clientId) || !validRegistrationIdentityId(identity.deviceId) {
				return "", connect.Id{}, errors.New("existing client custody has invalid identity")
			}
			// Refuse before the marker write and the refresh: either would
			// otherwise adopt and present an identity this caller never
			// recorded.
			if refused := retainedClientRefusal(retained, identity.clientId); refused != nil {
				return "", connect.Id{}, refused
			}
			// Observing existing custody consumes no creation authority. Its
			// stable marker survives token loss and excludes bearer timestamps.
			expected, err := existingClientCustodyMarker(scope, identity)
			if err != nil {
				return "", connect.Id{}, err
			}
			if legacyErr == nil && !bytes.Equal(legacy, expected) {
				return "", connect.Id{}, errors.New("existing client differs from its original identity custody")
			}
			if errors.Is(legacyErr, os.ErrNotExist) {
				if err := owner.write(legacyName, expected); err != nil {
					return "", connect.Id{}, err
				}
			}
		}
		// The credential is present, so the identity is settled: either the
		// platform accepts it and nothing changed, or it refuses it and the
		// refusal is what the caller has to report.
		token, id, err := refreshStoredClientJwtWithCustody(ctx, api, token, func(token string) error { return owner.write(clientName, []byte(token)) }, clearRejected, markRejected, false)
		if err != nil {
			if IsClientRevoked(err) {
				hooks.reportIdentity(IdentityOutcomeRevoked, "saved identity rejected")
			}
		} else {
			hooks.reportIdentity(IdentityOutcomeReused, "")
		}
		return token, id, err
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", connect.Id{}, err
	}
	// A caller that must present one recorded client has no creation authority
	// at all, and a durable operation it did not record is a creation waiting
	// to be submitted: an operation with no bound client would allocate a new
	// one, and an operation bound to another client would complete as custody
	// this caller must never receive. Refuse both before the request and name
	// the client that was required. A caller with no recorded client asserts no
	// expectation, so it presents whatever identity this slot already owns.
	if retained != nil && record != nil {
		var refused *RegistrationRefusedError
		if record.ClientId == "" {
			refused = &RegistrationRefusedError{Code: "retained_client_unbound"}
		} else if retained.ClientId != (connect.Id{}) && record.ClientId != retained.ClientId.String() {
			refused = &RegistrationRefusedError{Code: "retained_client_mismatch"}
		}
		if refused != nil {
			if retained.ClientId != (connect.Id{}) {
				refused.ExpectedClientId = retained.ClientId.String()
			}
			return "", connect.Id{}, refused
		}
	}
	// A provide-intent fallback keeps no server registration row, so a reply
	// that never arrived leaves a client this slot may own but cannot present.
	// The marker published before that request blocks every automatic creation
	// for the slot here, including replaying an unbound operation that could
	// allocate, until the operator has checked the network and removed it.
	// A present credential would have returned above; adopting it allocates
	// nothing, and the marker only guards creation.
	if record == nil || record.ClientId == "" {
		if _, err := owner.read(unresolvedAllocationName(clientName)); err == nil {
			return "", connect.Id{}, &RegistrationRefusedError{Code: "client_allocation_unresolved"}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", connect.Id{}, err
		}
	}
	// No credential is left to present, so whatever custody remains (an
	// existing-client marker, a rejection tombstone) names an identity this
	// slot cannot reach: the server is the only authority on whether that
	// identity is still valid, and there is nothing here to ask it with. The
	// slot therefore creates a new client below. An existing-client marker
	// never blocks that: it is evidence of a client this directory once owned,
	// not a refusal, and the old build's requirement to recover it by hand is
	// what left slots parked. Creation is the caller's standing decision.
	if record == nil && !allowCreate {
		return "", connect.Id{}, &RegistrationRefusedError{Code: "client_registration_disabled"}
	}
	// Path custody reads the token and its fingerprint from one file, so a
	// renewal renamed in between cannot mix two files (network_token.go).
	// Directory custody never compares fingerprints: any marker blocks.
	var bootstrap, fingerprint string
	if directory == nil {
		bootstrap, fingerprint, err = readNetworkCredential(networkPath)
	} else {
		bootstrap, err = readToken(networkPath)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", connect.Id{}, &RegistrationRefusedError{Code: "network_authentication_missing"}
		}
		return "", connect.Id{}, err
	}
	identity, err := registrationIdentity(bootstrap)
	if err != nil || !validRegistrationIdentityId(identity.NetworkId) || !validRegistrationIdentityId(identity.UserId) || identity.clientId != "" || identity.deviceId != "" {
		return "", connect.Id{}, errors.New("registration bootstrap does not name a network principal")
	}
	rejected := false
	if marker, err := readToken(rejectionPath(clientPath)); err == nil {
		blocks := directory != nil
		if !blocks {
			if blocks, err = networkCredentialMarkerBlocks(networkPath, fingerprint, marker); err != nil {
				return "", connect.Id{}, err
			}
		}
		// Only a tombstone that blocks this attempt is a refusal it can name;
		// one a new network sign-in has already outlived says nothing about
		// the identity being replaced.
		rejected = blocks
		if blocks {
			// A tombstone records a definite server rejection of this slot's
			// client. A retained versioned operation is still the record of an
			// identity the server bound to this key: replaying it can only
			// reproduce the rejection, and minting over it would replace a
			// bound identity behind the operator's back, so it stays explicit.
			// Confirmed saved-login removals require the checked replacement
			// path even when there is no versioned record.
			var proof RemovalProof
			if record != nil || json.Unmarshal([]byte(marker), &proof) == nil && proof.Confirmed {
				hooks.reportIdentity(IdentityOutcomeRevoked, "revoked identity retained")
				return "", connect.Id{}, &RegistrationRefusedError{Code: "client_revoked"}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", connect.Id{}, err
	}
	// What this attempt does to the slot's identity, reported once a
	// credential is installed below. A retained operation is completed as the
	// identity the server already bound, so completing it creates nothing; a
	// new operation is a first start when this directory held no identity at
	// all, and a replacement when it held one this slot could not present.
	outcome := IdentityOutcomeRecovered
	outcomeReason := ""
	if record == nil {
		if legacyErr == nil {
			outcome, outcomeReason = IdentityOutcomeMintedReplacement, "saved identity missing"
			if rejected {
				outcomeReason = "saved identity rejected"
			}
		} else {
			outcome = IdentityOutcomeMintedNew
		}
		// The fallback that may finish this refused attempt reports the same
		// replacement, though the marker is removed just below.
		if hooks.decision != nil {
			hooks.decision.replacedSavedIdentity = outcome == IdentityOutcomeMintedReplacement
		}
		// A new operation replaces custody that cannot produce a running slot.
		// The existing-client marker goes first: an interrupted mint then
		// leaves either the old marker intact or a complete new operation,
		// never a record beside a marker naming a different identity, which
		// every later start must refuse.
		if legacyErr == nil {
			if err := owner.remove(legacyName); err != nil {
				return "", connect.Id{}, err
			}
		}
		var requestId [32]byte
		if _, err := rand.Read(requestId[:]); err != nil {
			return "", connect.Id{}, err
		}
		scopeRaw, err := json.Marshal(scope)
		if err != nil {
			return "", connect.Id{}, err
		}
		digest := sha256.Sum256(scopeRaw)
		record = &registrationRecord{Schema: registrationRecordSchema, Scope: scope, Principal: identity.registrationPrincipal,
			Request: sdk.RegisterNetworkClientArgs{Schema: sdk.NetworkClientRegistrationSchema, RegistrationId: hex.EncodeToString(requestId[:]), ScopeSha256: hex.EncodeToString(digest[:]), DeviceDescription: description, ProvideIntent: scope.ClientRole == providerClientRole}}
		if err := validateRegistrationRecord(record, scope, description); err != nil {
			return "", connect.Id{}, err
		}
		raw, err := json.Marshal(record)
		if err != nil {
			return "", connect.Id{}, err
		}
		if err := owner.write(recordName, raw); err != nil {
			return "", connect.Id{}, err
		}
		if hooks.afterRequest != nil {
			if err := hooks.afterRequest(); err != nil {
				return "", connect.Id{}, err
			}
		}
	}
	if !record.Principal.equal(identity.registrationPrincipal) {
		return "", connect.Id{}, errors.New("registration bootstrap differs from the original principal")
	}
	if errors.Is(anchorErr, os.ErrNotExist) {
		anchor, err := registrationOperationAnchor(record)
		if err != nil {
			return "", connect.Id{}, err
		}
		if err := owner.write(anchorName, anchor); err != nil {
			return "", connect.Id{}, err
		}
	}
	api.SetByJwt(bootstrap)
	if err := owner.check(); err != nil {
		return "", connect.Id{}, err
	}
	if bootstrapStore != nil {
		if err := bootstrapStore.check(); err != nil {
			return "", connect.Id{}, err
		}
	}
	result, err := api.RegisterNetworkClientSyncWithContext(ctx, &record.Request)
	// an api from before provide intent refused the declaration. A bound
	// record's request is the one its api bound, and is never changed.
	if err != nil && record.Request.ProvideIntent && record.ClientId == "" && provideIntentRefusedByOlderApi(err) {
		result, err = registerWithoutProvideIntent(ctx, api, owner, recordName, anchorName, record)
	}
	if err != nil {
		// the request carried the bootstrap: a 401 rejects the network sign-in
		return "", connect.Id{}, networkCredentialRejection(err)
	}
	if result.Error != nil {
		return "", connect.Id{}, &RegistrationRefusedError{Code: result.Error.Code, Message: result.Error.Message}
	}
	clientId, deviceId := result.ClientId.String(), result.DeviceId.String()
	if err := validateRegistrationCredential(record, result.ByClientJwt, clientId, deviceId); err != nil {
		return "", connect.Id{}, &RegistrationResponseIdentityError{}
	}
	if record.ClientId == "" {
		record.ClientId, record.DeviceId = clientId, deviceId
		raw, err := json.Marshal(record)
		if err != nil {
			return "", connect.Id{}, err
		}
		if err := owner.write(recordName, raw); err != nil {
			return "", connect.Id{}, err
		}
		if hooks.afterBinding != nil {
			if err := hooks.afterBinding(); err != nil {
				return "", connect.Id{}, err
			}
		}
	}
	if err := owner.write(clientName, []byte(result.ByClientJwt)); err != nil {
		return "", connect.Id{}, err
	}
	if err := clearRejected(); err != nil {
		return "", connect.Id{}, err
	}
	api.SetByJwt(result.ByClientJwt)
	id, _ := connect.ParseId(clientId)
	hooks.reportIdentity(outcome, outcomeReason)
	return result.ByClientJwt, id, nil
}

// Independent pre-send custody distinguishes a never-sent initialization from
// a missing operation after possible server mutation. Server-side unique scope
// additionally refuses duplicate allocation if all local custody is lost.
func registrationOperationAnchor(record *registrationRecord) ([]byte, error) {
	original := *record
	original.ClientId, original.DeviceId = "", ""
	raw, err := json.Marshal(original)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(raw)
	return []byte(registrationRecordSchema + "\n" + record.Request.RegistrationId + "\n" + hex.EncodeToString(digest[:])), nil
}

// Every restart checks the complete original scope and payload, including the
// old description. Configuration changes cannot silently regenerate either.
func validateRegistrationRecord(record *registrationRecord, scope RegistrationScope, description string) error {
	if record == nil || record.Schema != registrationRecordSchema || !reflect.DeepEqual(record.Scope, scope) || record.Request.DeviceDescription != description || record.Request.DeviceSpec != "" || !validRegistrationIdentityId(record.Principal.NetworkId) || !validRegistrationIdentityId(record.Principal.UserId) {
		return errors.New("original registration scope or principal is invalid or changed")
	}
	// only a provider's registration declares provide intent. A provider
	// record from before the declaration keeps its original request.
	if record.Request.ProvideIntent && scope.ClientRole != providerClientRole {
		return errors.New("original registration declares provide intent for a role that does not provide")
	}
	raw, err := json.Marshal(scope)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(raw)
	if record.Request.ScopeSha256 != hex.EncodeToString(digest[:]) {
		return errors.New("original registration scope hash differs")
	}
	if _, err := sdk.EncodeNetworkClientRegistration(&record.Request); err != nil {
		return err
	}
	if (record.ClientId != "" || record.DeviceId != "") && (!validRegistrationIdentityId(record.ClientId) || !validRegistrationIdentityId(record.DeviceId)) {
		return errors.New("original registration has a partial client/device binding")
	}
	return nil
}

// The server-issued client/device claims must agree with both its response
// and any earlier durable binding. There is no response-selected replacement.
func validateRegistrationCredential(record *registrationRecord, token, clientId, deviceId string) error {
	identity, err := registrationIdentity(token)
	if err != nil || !validRegistrationIdentityId(clientId) || !validRegistrationIdentityId(deviceId) || identity.clientId != clientId || identity.deviceId != deviceId || !record.Principal.equal(identity.registrationPrincipal) || record.ClientId != "" && (record.ClientId != clientId || record.DeviceId != deviceId) {
		return errors.New("registered credential differs from its original principal or client/device binding")
	}
	return nil
}
