package core

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/WirelessCar/nauth/internal/domain"
	"github.com/WirelessCar/nauth/internal/domain/nauth"
	"github.com/WirelessCar/nauth/internal/ports/inbound"
	"github.com/WirelessCar/nauth/internal/ports/outbound"
	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

type AccountManager struct {
	natsSysClient                 outbound.NatsSysClient
	natsAccClient                 outbound.NatsAccountClient
	accountIDReader               outbound.AccountIDReader
	secretManager                 secretManager
	accountReconciliationInterval time.Duration
}

type accountJWTReconciliationResult struct {
	nauthState             nauth.AccountState
	validationOutcome      nauth.AccountValidationOutcome
	natsState              *domain.NatsAccountState
	natsObservationMessage string
}

func NewAccountManager(
	natsSysClient outbound.NatsSysClient,
	natsAccClient outbound.NatsAccountClient,
	accountIDReader outbound.AccountIDReader,
	secretClient outbound.SecretClient,
	accountReconciliationInterval time.Duration,
) (*AccountManager, error) {
	sm, err := newSecretManagerImpl(secretClient)
	if err != nil {
		return nil, err
	}
	return newAccountManager(natsSysClient, natsAccClient, accountIDReader, sm, accountReconciliationInterval)
}

func newAccountManager(
	natsSysClient outbound.NatsSysClient,
	natsAccClient outbound.NatsAccountClient,
	accountIDReader outbound.AccountIDReader,
	secretManager secretManager,
	accountReconciliationInterval time.Duration,
) (*AccountManager, error) {
	m := &AccountManager{
		natsSysClient:                 natsSysClient,
		natsAccClient:                 natsAccClient,
		accountIDReader:               accountIDReader,
		secretManager:                 secretManager,
		accountReconciliationInterval: accountReconciliationInterval,
	}
	if err := m.validate(); err != nil {
		return nil, err
	}
	return m, nil
}

func (a *AccountManager) validate() error {
	if a.accountIDReader == nil {
		return errors.New("accountIDReader is required")
	}
	if a.secretManager == nil {
		return errors.New("secretManager is required")
	}
	if a.natsSysClient == nil {
		return errors.New("natsSysClient is required")
	}
	if a.natsAccClient == nil {
		return errors.New("natsAccClient is required")
	}
	if a.accountReconciliationInterval <= 0 {
		return errors.New("accountReconciliationInterval must be greater than zero")
	}

	return nil
}

func (a *AccountManager) CreateOrUpdate(ctx context.Context, request nauth.AccountRequest) (*nauth.AccountResult, error) {
	if err := request.Validate(); err != nil {
		return nil, fmt.Errorf("invalid account request: %w", err)
	}

	cluster := request.ClusterTarget
	fixedAccountID := string(request.AccountID)

	accountSecrets, found, err := a.secretManager.GetSecrets(ctx, request.AccountRef, fixedAccountID)
	if fixedAccountID != "" {
		// Update
		if !found {
			return nil, fmt.Errorf("account secrets not found for account %s", fixedAccountID)
		}
		if err != nil {
			return nil, fmt.Errorf("failed to get account secrets for account %s: %w", fixedAccountID, err)
		}
		if fixedAccountID == cluster.SystemAdminCreds.AccountID {
			return nil, fmt.Errorf("reconciling system account is not supported")
		}
	} else if found && err != nil {
		// Create
		return nil, fmt.Errorf("existing account secrets are invalid; account creation requires manual intervention: %w", err)
	}

	var accountKeyPair nkeys.KeyPair
	var accountPublicKey string
	var accountSigningKeyPair nkeys.KeyPair

	if found {
		accountKeyPair = accountSecrets.Root
		accountPublicKey, err = accountKeyPair.PublicKey()
		if err != nil {
			return nil, fmt.Errorf("failed to extract account root public key from existing secret: %w", err)
		}
		accountSigningKeyPair = accountSecrets.Sign
	} else {
		accountKeyPair, err = nkeys.CreateAccount()
		if err != nil {
			return nil, fmt.Errorf("failed to create account root key pair: %w", err)
		}
		accountPublicKey, _ = accountKeyPair.PublicKey() // Safe due to new nkey

		accountSigningKeyPair, err = nkeys.CreateAccount()
		if err != nil {
			return nil, fmt.Errorf("failed to create account signing key pair: %w", err)
		}

		err = a.secretManager.ApplyRootSecret(ctx, request.AccountRef, accountKeyPair)
		if err != nil {
			return nil, fmt.Errorf("failed to apply account root secret: %w", err)
		}

		err = a.secretManager.ApplySignSecret(ctx, request.AccountRef, accountPublicKey, accountSigningKeyPair)
		if err != nil {
			return nil, fmt.Errorf("failed to apply account signing secret: %w", err)
		}
	}

	implicitSignPublicKey, err := accountSigningKeyPair.PublicKey()
	if err != nil {
		return nil, fmt.Errorf("failed to extract account signing public key: %w", err)
	}

	operatorSigningPublicKey, err := cluster.OperatorSigningKey.PublicKey()
	if err != nil {
		return nil, fmt.Errorf("failed to get operator signing public key: %w", err)
	}

	claimsBuilder := newAccountClaimsBuilder(accountPublicKey, request.JetStreamEnabled).
		displayName(getDisplayName(request)).
		signingKey(implicitSignPublicKey).
		accountLimits(request.AccountLimits).
		jetStreamLimits(request.JetStreamLimits).
		natsLimits(request.NatsLimits)

	for _, key := range request.SigningKeys {
		claimsBuilder.signingKey(key)
	}

	adoptions := nauth.NewAccountAdoptions()
	if err = adoptExportGroups(request.ExportGroups, claimsBuilder, adoptions); err != nil {
		return nil, fmt.Errorf("failed to adopt export groups: %w", err)
	}
	if err = adoptImportGroups(request.ImportGroups, claimsBuilder, adoptions); err != nil {
		return nil, fmt.Errorf("failed to adopt import groups: %w", err)
	}

	natsClaims, err := claimsBuilder.build()
	if err != nil {
		return nil, fmt.Errorf("failed to build NATS account claims: %w", err)
	}

	signedJwt, err := signAccountJWT(natsClaims, cluster.OperatorSigningKey)
	if err != nil {
		return nil, fmt.Errorf("failed to sign account jwt: %w", err)
	}

	claimsHash, err := domain.HashNatsAccountJWTClaims(signedJwt)
	if err != nil {
		return nil, fmt.Errorf("failed to hash account claims: %w", err)
	}

	reconciliation, err := a.reconcileAccountJWT(
		ctx,
		request,
		accountPublicKey,
		signedJwt,
		claimsHash,
	)
	if err != nil {
		return nil, err
	}

	nauthClaims, err := convertNatsAccountClaims(natsClaims)
	if err != nil {
		return nil, fmt.Errorf("failed to convert NATS account claims: %w", err)
	}
	return &nauth.AccountResult{
		AccountID:              accountPublicKey,
		AccountSignedBy:        operatorSigningPublicKey,
		Claims:                 &nauthClaims,
		State:                  reconciliation.nauthState,
		ValidationOutcome:      reconciliation.validationOutcome,
		NatsState:              reconciliation.natsState,
		NatsObservationMessage: reconciliation.natsObservationMessage,
		Adoptions:              adoptions,
	}, nil
}

func (a *AccountManager) reconcileAccountJWT(
	ctx context.Context,
	request nauth.AccountRequest,
	accountID string,
	desiredJWT string,
	desiredClaimsHash string,
) (*accountJWTReconciliationResult, error) {
	log := logf.FromContext(ctx)
	claimsChanged := request.State.ClaimsHash == "" || request.State.ClaimsHash != desiredClaimsHash
	stateValidationFresh, freshnessReason := a.canReuseAccountStateValidation(
		request.State,
		desiredClaimsHash,
		request.ImportDependenciesHash,
		time.Now(),
	)
	if stateValidationFresh {
		log.V(1).Info("Skipped Account state validation because the desired state is unchanged and the previous validation is fresh",
			"accountID", accountID,
			"desiredClaimsHash", desiredClaimsHash,
			"observedClaimsHash", request.State.ObservedClaimsHash,
			"observedStatus", request.State.ObservedStatus,
			"stateValidatedAt", request.State.StateValidatedAt)
		return &accountJWTReconciliationResult{
			nauthState:        request.State,
			validationOutcome: nauth.AccountValidationReady,
		}, nil
	}
	log.V(1).Info("Account state validation is not fresh; reconciling NATS state",
		"accountID", accountID,
		"desiredClaimsHash", desiredClaimsHash,
		"observedClaimsHash", request.State.ObservedClaimsHash,
		"observedStatus", request.State.ObservedStatus,
		"stateValidatedAt", request.State.StateValidatedAt,
		"reason", freshnessReason)

	sysConn, err := a.natsSysClient.Connect(request.ClusterTarget.NatsURL, request.ClusterTarget.TLS, request.ClusterTarget.SystemAdminCreds)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to NATS cluster: %w", err)
	}
	defer sysConn.Disconnect()

	if !claimsChanged {
		lastObservationIncomplete := request.State.ObservedStatus == domain.NatsAccountStateIncomplete
		remoteJWT, err := sysConn.LookupAccountJWT(accountID)
		if err != nil {
			return nil, fmt.Errorf("failed to validate account jwt in NATS: %w", err)
		}

		if remoteJWT != "" {
			remoteClaimsHash, err := domain.HashNatsAccountJWTClaims(remoteJWT)
			if err != nil {
				return nil, fmt.Errorf("failed to validate remote account jwt: %w", err)
			}
			if remoteClaimsHash == desiredClaimsHash && !lastObservationIncomplete {
				// The remote JWT already matches the desired claims.
				log.V(1).Info("Skipped Account JWT upload because the remote state already matches the desired state",
					"accountID", accountID, "claimsHash", desiredClaimsHash)
				return a.observeAccountState(sysConn, accountID, desiredClaimsHash, request.ImportDependenciesHash)
			}
			if remoteClaimsHash == desiredClaimsHash && lastObservationIncomplete {
				log.V(1).Info("Re-uploading Account JWT because the last NATS observation was incomplete",
					"accountID", accountID, "claimsHash", desiredClaimsHash)
			} else {
				log.Info("Detected Account JWT drift in NATS; uploading desired claims",
					"accountID", accountID, "remoteClaimsHash", remoteClaimsHash, "claimsHash", desiredClaimsHash)
			}
		} else {
			log.Info("Account JWT is missing in NATS; uploading desired claims", "accountID", accountID, "claimsHash", desiredClaimsHash)
		}
	}

	if err := sysConn.UploadAccountJWT(desiredJWT); err != nil {
		return nil, fmt.Errorf("failed to upload account jwt: %w", err)
	}
	log.V(1).Info("Uploaded Account JWT to NATS",
		"name", request.AccountRef.Name,
		"namespace", request.AccountRef.Namespace,
		"accountID", accountID,
		"natsClusterUID", request.ClusterTarget.UID,
		"prevClaimsHash", request.State.ClaimsHash,
		"claimsHash", desiredClaimsHash)
	return a.observeAccountState(sysConn, accountID, desiredClaimsHash, request.ImportDependenciesHash)
}

func (a *AccountManager) canReuseAccountStateValidation(state nauth.AccountState, desiredClaimsHash, importDependenciesHash string, now time.Time) (bool, string) {
	if state.ClaimsHash == "" || state.ClaimsHash != desiredClaimsHash {
		return false, "desired claims hash changed"
	}
	if state.ObservedImportDependenciesHash != importDependenciesHash {
		return false, "import dependencies changed"
	}
	if state.StateValidatedAt.IsZero() {
		return false, "state has not been validated"
	}
	if state.StateValidatedAt.After(now) {
		return false, "validation timestamp is in the future"
	}
	if now.Sub(state.StateValidatedAt) >= a.accountReconciliationInterval {
		return false, "validation has expired"
	}
	if state.ObservedStatus != domain.NatsAccountStateComplete {
		return false, "last observed NATS state was not Complete"
	}
	if state.ObservedClaimsHash != desiredClaimsHash {
		return false, "observed claims hash does not match desired claims"
	}
	return true, ""
}

func (a *AccountManager) observeAccountState(
	sysConn outbound.NatsSysConnection,
	accountID string,
	desiredClaimsHash string,
	importDependenciesHash string,
) (*accountJWTReconciliationResult, error) {
	if err := sysConn.RequestAccountLoad(accountID); err != nil {
		return unknownAccountStateResult(
			desiredClaimsHash,
			domain.NatsAccountState{Status: domain.NatsAccountStateUnknown},
			fmt.Sprintf("failed to request runtime Account load: %v", err),
		), nil
	}

	natsState, err := sysConn.LookupAccountState(accountID)
	if err != nil {
		if natsState.Status == domain.NatsAccountStateUnknown {
			return unknownAccountStateResult(desiredClaimsHash, natsState, err.Error()), nil
		}
		return nil, fmt.Errorf("failed to validate account state in NATS: %w", err)
	}
	if natsState.Status == domain.NatsAccountStateUnknown {
		return unknownAccountStateResult(
			desiredClaimsHash,
			natsState,
			"NATS account completeness could not be established",
		), nil
	}

	return &accountJWTReconciliationResult{
		nauthState: nauth.AccountState{
			ClaimsHash:                     desiredClaimsHash,
			ObservedServerID:               natsState.ServerID,
			ObservedClaimsHash:             natsState.ClaimsHash,
			ObservedStatus:                 natsState.Status,
			StateValidatedAt:               time.Now(),
			ObservedImportDependenciesHash: importDependenciesHash,
		},
		validationOutcome: accountValidationOutcome(natsState, desiredClaimsHash),
		natsState:         &natsState,
	}, nil
}

func accountValidationOutcome(state domain.NatsAccountState, desiredClaimsHash string) nauth.AccountValidationOutcome {
	if state.Status == domain.NatsAccountStateUnknown {
		return nauth.AccountValidationUnknown
	}
	if state.Status == domain.NatsAccountStateComplete && !state.HasInvalidImports() && state.MatchesClaimsHash(desiredClaimsHash) {
		return nauth.AccountValidationReady
	}
	return nauth.AccountValidationPending
}

func unknownAccountStateResult(
	desiredClaimsHash string,
	natsState domain.NatsAccountState,
	message string,
) *accountJWTReconciliationResult {
	return &accountJWTReconciliationResult{
		nauthState: nauth.AccountState{
			ClaimsHash:     desiredClaimsHash,
			ObservedStatus: domain.NatsAccountStateUnknown,
		},
		validationOutcome:      nauth.AccountValidationUnknown,
		natsState:              &natsState,
		natsObservationMessage: message,
	}
}

func (a *AccountManager) FindAccountID(ctx context.Context, reference nauth.AccountReference) (nauth.AccountID, bool, error) {
	if err := reference.AccountRef.Validate(); err != nil {
		return "", false, fmt.Errorf("invalid account reference: %w", err)
	}

	// TODO: [#196] Only lookup account root secret.
	accountSecrets, found, err := a.secretManager.GetSecrets(ctx, reference.AccountRef, string(reference.AccountID))
	if err != nil {
		return "", false, fmt.Errorf("failed to get account secrets for account ID lookup: %w", err)
	}
	if !found {
		return "", false, nil
	}

	accountPublicKey, err := accountSecrets.Root.PublicKey()
	if err != nil {
		return "", false, fmt.Errorf("failed to extract account root public key from existing secret: %w", err)
	}
	return nauth.AccountID(accountPublicKey), true, nil
}

func adoptExportGroups(groups nauth.ExportGroups, claimsBuilder *accountClaimsBuilder, adoptions *nauth.AccountAdoptions) error {
	for _, exp := range groups {
		adoptionResult := nauth.AdoptionResult{Ref: exp.Ref}
		err := claimsBuilder.addExportGroup(*exp)
		if err != nil {
			if exp.Required {
				return fmt.Errorf("failed to include required export group %q: %w", exp.Ref, err)
			}
			adoptionResult.Failure = nauth.AdoptionFailureConflict
			adoptionResult.Message = err.Error()
		}
		if err = adoptions.Exports.Add(adoptionResult); err != nil {
			return fmt.Errorf("failed to add adoption result for export group %q: %w", exp.Ref, err)
		}
	}
	return nil
}

func adoptImportGroups(groups nauth.ImportGroups, claimsBuilder *accountClaimsBuilder, adoptions *nauth.AccountAdoptions) error {
	for _, imp := range groups {
		adoptionResult := nauth.AdoptionResult{Ref: imp.Ref}
		err := claimsBuilder.addImportGroup(*imp)
		if err != nil {
			if imp.Required {
				return fmt.Errorf("failed to include required import group %q: %w", imp.Ref, err)
			}
			adoptionResult.Failure = nauth.AdoptionFailureConflict
			adoptionResult.Message = err.Error()
		}
		if err = adoptions.Imports.Add(adoptionResult); err != nil {
			return fmt.Errorf("failed to add adoption result for import group %q: %w", imp.Ref, err)
		}
	}
	return nil
}

func signAccountJWT(claims *jwt.AccountClaims, operatorSigningKey nkeys.KeyPair) (string, error) {
	claimsVal := &jwt.ValidationResults{}
	claims.Validate(claimsVal)
	if errs := claimsVal.Errors(); len(errs) > 0 {
		return "", fmt.Errorf("account claims validation failed: %v", errs)
	}
	return claims.Encode(operatorSigningKey)
}

func (a *AccountManager) Import(ctx context.Context, reference nauth.AccountReference) (*nauth.AccountResult, error) {
	if err := reference.Validate(); err != nil {
		return nil, fmt.Errorf("invalid account reference: %w", err)
	}
	accountRef := reference.AccountRef
	cluster := reference.ClusterTarget

	accountID := string(reference.AccountID)
	if accountID == "" {
		return nil, fmt.Errorf("account ID is missing for account %s during import", accountRef)
	}

	secrets, found, err := a.secretManager.GetSecrets(ctx, accountRef, accountID)
	if err != nil {
		return nil, fmt.Errorf("failed to get secrets for account %s during import: %w", accountID, err)
	}
	if !found {
		return nil, fmt.Errorf("account secrets not found for account %s during import", accountID)
	}

	accountRootKeyPair := secrets.Root
	accountRootPublicKey, err := accountRootKeyPair.PublicKey()
	if err != nil {
		return nil, fmt.Errorf("failed to get account public key for account %s from existing seed during import: %w", accountID, err)
	}
	if accountRootPublicKey != accountID {
		return nil, fmt.Errorf("account root seed does not match account ID during import: expected %s, got %s", accountID, accountRootPublicKey)
	}

	sysConn, err := a.natsSysClient.Connect(cluster.NatsURL, cluster.TLS, cluster.SystemAdminCreds)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to NATS cluster during import: %w", err)
	}
	defer sysConn.Disconnect()
	accountJWT, err := sysConn.LookupAccountJWT(accountID)
	if err != nil {
		return nil, fmt.Errorf("failed to lookup account jwt for account %s during import: %w", accountID, err)
	}
	if len(accountJWT) == 0 {
		return nil, fmt.Errorf("account jwt for account %s not found during import", accountID)
	}
	natsClaims, err := jwt.DecodeAccountClaims(accountJWT)
	if err != nil {
		return nil, fmt.Errorf("failed to decode account jwt for account %s during import: %w", accountID, err)
	}

	nauthClaims, err := convertNatsAccountClaims(natsClaims)
	if err != nil {
		return nil, fmt.Errorf("failed to convert NATS account claims for account %s during import: %w", accountID, err)
	}
	claimsHash, err := domain.HashNatsAccountJWTClaims(accountJWT)
	if err != nil {
		return nil, fmt.Errorf("failed to hash account claims during import: %w", err)
	}
	reconciliation, err := a.observeAccountState(
		sysConn,
		accountID,
		claimsHash,
		"",
	)
	if err != nil {
		return nil, err
	}
	return &nauth.AccountResult{
		AccountID:              accountID,
		AccountSignedBy:        natsClaims.Issuer,
		Claims:                 &nauthClaims,
		State:                  reconciliation.nauthState,
		ValidationOutcome:      reconciliation.validationOutcome,
		NatsState:              reconciliation.natsState,
		NatsObservationMessage: reconciliation.natsObservationMessage,
	}, nil
}

func (a *AccountManager) Delete(ctx context.Context, reference nauth.AccountReference) error {
	if err := reference.Validate(); err != nil {
		return fmt.Errorf("invalid account reference: %w", err)
	}
	cluster := reference.ClusterTarget

	operatorPublicKey, err := cluster.OperatorSigningKey.PublicKey()
	if err != nil {
		return fmt.Errorf("failed to get operator signing public key: %w", err)
	}

	accountID := string(reference.AccountID)
	if accountID == "" {
		return fmt.Errorf("account ID is missing for account %s", reference.AccountRef)
	}

	accountSecrets, accountSecretsFound, err := a.secretManager.GetSecrets(ctx, reference.AccountRef, accountID)
	if err != nil {
		return fmt.Errorf("failed to get secrets for account: %w", err)
	}
	sysConn, err := a.natsSysClient.Connect(cluster.NatsURL, cluster.TLS, cluster.SystemAdminCreds)
	if err != nil {
		return fmt.Errorf("failed to connect to NATS: %w", err)
	}
	defer sysConn.Disconnect()

	// Stream enumeration needs the Account secrets to mint a temporary user JWT.
	// If they're missing, skip the check and continue with deletion.
	if accountSecretsFound {
		// Confirm the account still has a JWT in the cluster before checking streams.
		// A valid temporary user JWT cannot authenticate once the account is gone, so
		// trying the stream lookup first only reports a lost NATS connection.
		accountJWT, err := sysConn.LookupAccountJWT(accountID)
		if err != nil {
			return fmt.Errorf("failed to look up account JWT before deletion: %w", err)
		}
		if accountJWT == "" {
			logf.FromContext(ctx).Info("Skipping JetStream stream check because Account JWT is absent from NATS",
				"name", reference.AccountRef.Name,
				"namespace", reference.AccountRef.Namespace,
				"accountID", accountID,
				"natsClusterUID", cluster.UID)
		} else {
			streams, err := a.listAccountStreams(cluster, accountSecrets, accountID)
			if err != nil {
				return fmt.Errorf("failed to list account streams: %w", err)
			}
			if len(streams) > 0 {
				return fmt.Errorf("account deletion aborted due to %d JetStream Stream(s) still exist for account: %s", len(streams), streams)
			}
		}
	}

	// Delete is done by signing a jwt with a list of accounts to be deleted
	deleteClaim := jwt.NewGenericClaims(operatorPublicKey)
	deleteClaim.Data["accounts"] = []string{accountID}

	deleteJwt, err := deleteClaim.Encode(cluster.OperatorSigningKey)
	if err != nil {
		return fmt.Errorf("failed to sign account JWT: %w", err)
	}

	err = sysConn.DeleteAccountJWT(deleteJwt)
	if err != nil {
		return fmt.Errorf("failed to delete account JWT in NATS: %w", err)
	}

	// Report the NATS acknowledgement even if secret cleanup fails.
	logf.FromContext(ctx).Info("NATS acknowledged Account JWT deletion",
		"name", reference.AccountRef.Name,
		"namespace", reference.AccountRef.Namespace,
		"accountID", accountID,
		"natsClusterUID", cluster.UID)

	err = a.secretManager.DeleteAll(ctx, reference.AccountRef, accountID)
	if err != nil {
		return fmt.Errorf("failed to delete account secrets: %w", err)
	}

	return nil
}

func (a *AccountManager) listAccountStreams(cluster nauth.ClusterTarget, accountSecrets *Secrets, accountID string) ([]string, error) {
	tempUserCreds, err := createTempJetStreamCreds(accountID, accountSecrets.Sign)
	if err != nil {
		return nil, fmt.Errorf("failed to create temporary account JetStream credentials: %w", err)
	}

	accConn, err := a.natsAccClient.Connect(cluster.NatsURL, cluster.TLS, *tempUserCreds)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to NATS cluster for JetStream streams lookup: %w", err)
	}
	defer accConn.Disconnect()

	streamNames, err := accConn.ListAccountStreams()
	if err != nil {
		return nil, fmt.Errorf("failed to lookup account JetStream streams: %w", err)
	}
	return streamNames, nil
}

// createTempJetStreamCreds mints short-lived user credentials for the account's JetStream API.
// The JWT must be issued by an account signing key, never the account identity key: operators
// with strict signing key usage reject user JWTs that the identity key signs directly.
func createTempJetStreamCreds(accountID string, accountSigningKey nkeys.KeyPair) (*domain.NatsUserCreds, error) {
	userKeyPair, _ := nkeys.CreateUser()
	userPublicKey, _ := userKeyPair.PublicKey()
	userSeed, _ := userKeyPair.Seed()

	claims := jwt.NewUserClaims(userPublicKey)
	claims.IssuerAccount = accountID
	claims.Expires = time.Now().Add(30 * time.Second).Unix()
	claims.Permissions = jwt.Permissions{
		Pub: jwt.Permission{
			Allow: jwt.StringList{"$JS.API.>"},
		},
		Sub: jwt.Permission{
			Allow: jwt.StringList{"_INBOX.>"},
		},
	}

	userJWT, err := claims.Encode(accountSigningKey)
	if err != nil {
		return nil, fmt.Errorf("sign temporary user JWT: %w", err)
	}
	userCreds, err := jwt.FormatUserConfig(userJWT, userSeed)
	if err != nil {
		return nil, fmt.Errorf("format temporary user credentials: %w", err)
	}

	natsUserCreds, err := domain.NewNatsUserCreds(userCreds)
	if err != nil {
		return nil, fmt.Errorf("build user credentials: %w", err)
	}
	return natsUserCreds, nil
}

func (a *AccountManager) SignUserJWT(ctx context.Context, req UserSigningRequest) (*SignedUserJWT, error) {
	if err := req.AccountRef.Validate(); err != nil {
		return nil, fmt.Errorf("invalid account reference %q: %w", req.AccountRef, err)
	}
	accountID, err := a.accountIDReader.GetAccountID(ctx, req.AccountRef)
	if err != nil {
		return nil, fmt.Errorf("failed to lookup Account ID for %q during user JWT signing: %w", req.AccountRef, err)
	}
	if req.Claims.IssuerAccount != "" && req.Claims.IssuerAccount != string(accountID) {
		return nil, fmt.Errorf("claims issuer account ID %s does not match %s bound to account %q during user JWT signing", req.Claims.IssuerAccount, accountID, req.AccountRef)
	}
	if req.Claims.IssuerAccount == "" {
		req.Claims.IssuerAccount = string(accountID)
	}
	claimsVal := &jwt.ValidationResults{}
	req.Claims.Validate(claimsVal)
	if errs := claimsVal.Errors(); len(errs) > 0 {
		return nil, fmt.Errorf("claims validation failed during user JWT signing: %v", claimsVal.Errors())
	}

	var signingPair nkeys.KeyPair
	if req.Seed != nil {
		signingPair, err = nkeys.FromSeed(req.Seed)
		if err != nil {
			return nil, fmt.Errorf("failed to load signing key from seed: %w", err)
		}
	} else {
		accountSecrets, found, err := a.secretManager.GetSecrets(ctx, req.AccountRef, string(accountID))
		if err != nil {
			return nil, fmt.Errorf("failed to get account secrets for user JWT signing: %w", err)
		}
		if !found {
			return nil, fmt.Errorf("account secrets not found for user JWT signing")
		}
		signingPair = accountSecrets.Sign
	}

	signPubKey, err := signingPair.PublicKey()
	if err != nil {
		return nil, fmt.Errorf("failed to get account signing public key for user JWT signing: %w", err)
	}
	userJWT, err := req.Claims.Encode(signingPair)
	if err != nil {
		return nil, fmt.Errorf("failed to sign user JWT using %s for account %s (%q): %w", signPubKey, accountID, req.AccountRef, err)
	}
	return &SignedUserJWT{
		UserJWT:   userJWT,
		AccountID: string(accountID),
		SignedBy:  signPubKey,
	}, nil
}

func getDisplayName(request nauth.AccountRequest) string {
	if request.DisplayName != "" {
		return request.DisplayName
	}
	return request.AccountRef.String()
}

var _ inbound.AccountManager = (*AccountManager)(nil)
var _ UserJWTSigner = (*AccountManager)(nil)
