package nats

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/WirelessCar/nauth/internal/domain"
	"github.com/WirelessCar/nauth/internal/ports/outbound"
	"github.com/WirelessCar/nauth/internal/testutil"
	"github.com/nats-io/jwt/v2"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
	"github.com/stretchr/testify/require"
)

func TestGeneral_ExportImport_ShouldSucceed(t *testing.T) {
	op := newOperator(t)
	accExpKey := testutil.CreateNatsTestAccountKey()
	accImpKey := testutil.CreateNatsTestAccountKey()

	tcs := []struct {
		name   string
		accExp account
		accImp account
	}{
		{
			name: "PublicExportOfWildcard_ImportedWithExplicitSubject",
			accExp: newAccountWithKey(t, op, accExpKey, func(accPubKey string, claims *jwt.AccountClaims) {
				claims.Exports.Add(&jwt.Export{
					Subject:  "foo.*",
					Type:     jwt.Stream,
					TokenReq: false,
				})
			}),
			accImp: newAccountWithKey(t, op, accImpKey, func(accPubKey string, claims *jwt.AccountClaims) {
				claims.Imports.Add(&jwt.Import{
					Account: accExpKey.PublicKey,
					Subject: "foo.hello",
					Type:    jwt.Stream,
				})
			}),
		},
		{
			name: "TokenRequiredExportOfWildcardSubject_ImportedWithExplicitSubjectAndMatchingActivationToken",
			accExp: newAccountWithKey(t, op, accExpKey, func(accPubKey string, claims *jwt.AccountClaims) {
				claims.Exports.Add(&jwt.Export{
					Subject:  "foo.*",
					Type:     jwt.Stream,
					TokenReq: true,
				})
			}),
			accImp: newAccountWithKey(t, op, accImpKey, func(accPubKey string, claims *jwt.AccountClaims) {
				claims.Imports.Add(&jwt.Import{
					Account: accExpKey.PublicKey,
					Subject: "foo.hello",
					Token:   newActivationToken(t, accExpKey, accImpKey.PublicKey, "foo.hello", jwt.Stream),
					Type:    jwt.Stream,
				})
			}),
		},
		{
			name: "TokenRequiredExportOfWildcardSubject_ImportedWithExplicitSubjectAndWildcardActivationToken",
			accExp: newAccountWithKey(t, op, accExpKey, func(accPubKey string, claims *jwt.AccountClaims) {
				claims.Exports.Add(&jwt.Export{
					Subject:  "foo.*",
					Type:     jwt.Stream,
					TokenReq: true,
				})
			}),
			accImp: newAccountWithKey(t, op, accImpKey, func(accPubKey string, claims *jwt.AccountClaims) {
				claims.Imports.Add(&jwt.Import{
					Account: accExpKey.PublicKey,
					Subject: "foo.hello",
					Token:   newActivationToken(t, accExpKey, accImpKey.PublicKey, "foo.*", jwt.Stream),
					Type:    jwt.Stream,
				})
			}),
		},
		{
			name: "TokenRequiredExportOfExplicitSubject_ImportedWithExplicitSubjectAndWildcardActivationToken",
			accExp: newAccountWithKey(t, op, accExpKey, func(accPubKey string, claims *jwt.AccountClaims) {
				claims.Exports.Add(&jwt.Export{
					Subject:  "foo.hello",
					Type:     jwt.Stream,
					TokenReq: true,
				})
			}),
			accImp: newAccountWithKey(t, op, accImpKey, func(accPubKey string, claims *jwt.AccountClaims) {
				claims.Imports.Add(&jwt.Import{
					Account: accExpKey.PublicKey,
					Subject: "foo.hello",
					Token:   newActivationToken(t, accExpKey, accImpKey.PublicKey, "foo.*", jwt.Stream),
					Type:    jwt.Stream,
				})
			}),
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			server, sysConn := runServer(t, op)

			require.NoError(t, applyAccountJWT(t, server, sysConn, tc.accExp))
			require.NoError(t, applyAccountJWT(t, server, sysConn, tc.accImp))

			accExpConn := connectWithUserCreds(t, server, newUserCreds(t, tc.accExp))
			accImpConn := connectWithUserCreds(t, server, newUserCreds(t, tc.accImp))

			sub, err := accImpConn.SubscribeSync("foo.*")
			require.NoError(t, err)
			require.NoError(t, accImpConn.Flush())

			require.NoError(t, accExpConn.Publish("foo.bar", []byte("bar")))
			require.NoError(t, accExpConn.Publish("foo.hello", []byte("hello")))
			require.NoError(t, accExpConn.Flush())

			msg, err := sub.NextMsg(time.Second)
			require.NoError(t, err)
			require.Equal(t, "foo.hello", msg.Subject)
			require.Equal(t, []byte("hello"), msg.Data)

			_, err = sub.NextMsg(200 * time.Millisecond)
			require.ErrorIs(t, err, nats.ErrTimeout)
		})
	}
}

func TestGeneral_ApplyAccount_ShouldFail(t *testing.T) {
	op := newOperator(t)
	accExpKey := testutil.CreateNatsTestAccountKey()
	accImpKey := testutil.CreateNatsTestAccountKey()

	tcs := []struct {
		name      string
		acc       account
		expectErr string
	}{
		{
			name: "ImportWildcardSubjectDoesNotMatchTokenSubject",
			acc: newAccountWithKey(t, op, accImpKey, func(accPubKey string, claims *jwt.AccountClaims) {
				claims.Imports.Add(&jwt.Import{
					Account: accExpKey.PublicKey,
					Subject: "foo.*",
					Token:   newActivationToken(t, accExpKey, accImpKey.PublicKey, "foo.hello", jwt.Stream),
					Type:    jwt.Stream,
				})
			}),
			expectErr: "[500] jwt validation failed - validation errors: [activation token import subject \"foo.hello\" doesn't match import \"foo.*\"]",
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			server, sysConn := runServer(t, op)
			err := applyAccountJWT(t, server, sysConn, tc.acc)
			require.ErrorContains(t, err, "failed to apply account JWT")
			require.ErrorContains(t, err, tc.expectErr)
		})
	}
}

func TestConnection_LookupAccountState_ShouldReturnIncompleteImportState(t *testing.T) {
	op := newOperator(t)
	missingExportAccount := testutil.CreateNatsTestAccountKey()
	account := newAccount(t, op, func(_ string, claims *jwt.AccountClaims) {
		claims.Imports.Add(&jwt.Import{
			Account: missingExportAccount.PublicKey,
			Subject: "foo.>",
			Type:    jwt.Stream,
		})
	})
	server, sysConn := runServer(t, op)
	require.NoError(t, applyAccountJWT(t, server, sysConn, account))

	state, err := (&connection{conn: sysConn}).LookupAccountState(account.key.PublicKey)

	require.NoError(t, err)
	require.Equal(t, domain.NatsAccountStateIncomplete, state.Status)
	require.Equal(t, account.key.PublicKey, state.AccountID)
	require.NotEmpty(t, state.ServerID)
	expectedClaimsHash, err := domain.HashNatsAccountJWTClaims(account.jwt)
	require.NoError(t, err)
	require.Equal(t, expectedClaimsHash, state.ClaimsHash)
}

func TestConnection_RequestAccountLoad_ShouldMakeUploadedAccountVisibleToAccountz(t *testing.T) {
	op := newOperator(t)
	account := newAccount(t, op, nil)
	_, sysConn := runServer(t, op)
	conn := &connection{conn: sysConn}

	require.NoError(t, conn.UploadAccountJWT(account.jwt))
	state, err := conn.LookupAccountState(account.key.PublicKey)
	require.Equal(t, domain.NatsAccountStateUnknown, state.Status)
	require.ErrorContains(t, err, "does not exist")

	require.NoError(t, conn.RequestAccountLoad(account.key.PublicKey))
	state, err = conn.LookupAccountState(account.key.PublicKey)

	require.NoError(t, err)
	require.Equal(t, domain.NatsAccountStateComplete, state.Status)
	require.Equal(t, account.key.PublicKey, state.AccountID)
	expectedClaimsHash, err := domain.HashNatsAccountJWTClaims(account.jwt)
	require.NoError(t, err)
	require.Equal(t, expectedClaimsHash, state.ClaimsHash)
}

func TestConnection_RequestAccountLoad_ShouldExposeIncompleteImportState(t *testing.T) {
	op := newOperator(t)
	missingExportAccount := testutil.CreateNatsTestAccountKey()
	account := newAccount(t, op, func(_ string, claims *jwt.AccountClaims) {
		claims.Imports.Add(&jwt.Import{
			Account: missingExportAccount.PublicKey,
			Subject: "foo.>",
			Type:    jwt.Stream,
		})
	})
	_, sysConn := runServer(t, op)
	conn := &connection{conn: sysConn}

	require.NoError(t, conn.UploadAccountJWT(account.jwt))
	state, err := conn.LookupAccountState(account.key.PublicKey)
	require.Equal(t, domain.NatsAccountStateUnknown, state.Status)
	require.ErrorContains(t, err, "does not exist")

	require.NoError(t, conn.RequestAccountLoad(account.key.PublicKey))
	state, err = conn.LookupAccountState(account.key.PublicKey)

	require.NoError(t, err)
	require.Equal(t, domain.NatsAccountStateIncomplete, state.Status)
	require.Equal(t, account.key.PublicKey, state.AccountID)
	expectedClaimsHash, err := domain.HashNatsAccountJWTClaims(account.jwt)
	require.NoError(t, err)
	require.Equal(t, expectedClaimsHash, state.ClaimsHash)
}

func TestConnection_RequestAccountLoad_ShouldExposeCompleteStateForValidImport(t *testing.T) {
	op := newOperator(t)
	exportAccountKey := testutil.CreateNatsTestAccountKey()
	importAccount := newAccount(t, op, func(_ string, claims *jwt.AccountClaims) {
		claims.Imports.Add(&jwt.Import{
			Account: exportAccountKey.PublicKey,
			Subject: "foo.hello",
			Type:    jwt.Stream,
		})
	})
	exportAccount := newAccountWithKey(t, op, exportAccountKey, func(_ string, claims *jwt.AccountClaims) {
		claims.Exports.Add(&jwt.Export{
			Subject: "foo.hello",
			Type:    jwt.Stream,
		})
	})
	_, sysConn := runServer(t, op)
	conn := &connection{conn: sysConn}

	require.NoError(t, conn.UploadAccountJWT(exportAccount.jwt))
	require.NoError(t, conn.UploadAccountJWT(importAccount.jwt))
	state, err := conn.LookupAccountState(importAccount.key.PublicKey)
	require.Equal(t, domain.NatsAccountStateUnknown, state.Status)
	require.ErrorContains(t, err, "does not exist")

	require.NoError(t, conn.RequestAccountLoad(importAccount.key.PublicKey))
	state, err = conn.LookupAccountState(importAccount.key.PublicKey)

	require.NoError(t, err)
	require.Equal(t, domain.NatsAccountStateComplete, state.Status)
	require.Equal(t, importAccount.key.PublicKey, state.AccountID)
	expectedClaimsHash, err := domain.HashNatsAccountJWTClaims(importAccount.jwt)
	require.NoError(t, err)
	require.Equal(t, expectedClaimsHash, state.ClaimsHash)
	require.Contains(t, state.Imports, domain.NatsAccountImport{
		AccountID:    exportAccountKey.PublicKey,
		Subject:      "foo.hello",
		LocalSubject: "foo.hello",
		Type:         "stream",
	})
}

func TestConnection_RequestAccountLoad_ShouldObserveUpdatedLoadedAccount(t *testing.T) {
	op := newOperator(t)
	accountKey := testutil.CreateNatsTestAccountKey()
	accountV1 := newAccountWithKey(t, op, accountKey, nil)
	accountV2 := newAccountWithKey(t, op, accountKey, func(_ string, claims *jwt.AccountClaims) {
		claims.Exports.Add(&jwt.Export{
			Subject: "foo.hello",
			Type:    jwt.Stream,
		})
	})
	_, sysConn := runServer(t, op)
	conn := &connection{conn: sysConn}

	require.NoError(t, conn.UploadAccountJWT(accountV1.jwt))
	state, err := conn.LookupAccountState(accountV1.key.PublicKey)
	require.Equal(t, domain.NatsAccountStateUnknown, state.Status)
	require.ErrorContains(t, err, "does not exist")

	require.NoError(t, conn.RequestAccountLoad(accountV1.key.PublicKey))
	state, err = conn.LookupAccountState(accountV1.key.PublicKey)
	require.NoError(t, err)
	require.Equal(t, domain.NatsAccountStateComplete, state.Status)
	require.Equal(t, accountV1.key.PublicKey, state.AccountID)

	require.NoError(t, conn.UploadAccountJWT(accountV2.jwt))
	require.NoError(t, conn.RequestAccountLoad(accountV2.key.PublicKey))
	state, err = conn.LookupAccountState(accountV2.key.PublicKey)

	require.NoError(t, err)
	require.Equal(t, domain.NatsAccountStateComplete, state.Status)
	require.Equal(t, accountV2.key.PublicKey, state.AccountID)
	expectedClaimsHash, err := domain.HashNatsAccountJWTClaims(accountV2.jwt)
	require.NoError(t, err)
	require.Equal(t, expectedClaimsHash, state.ClaimsHash)
}

func TestConnection_LookupAccountState_ShouldReturnCompleteState(t *testing.T) {
	op := newOperator(t)
	account := newAccount(t, op, nil)
	server, sysConn := runServer(t, op)
	require.NoError(t, applyAccountJWT(t, server, sysConn, account))

	state, err := (&connection{conn: sysConn}).LookupAccountState(account.key.PublicKey)

	require.NoError(t, err)
	require.Equal(t, domain.NatsAccountStateComplete, state.Status)
	require.Equal(t, account.key.PublicKey, state.AccountID)
	require.NotEmpty(t, state.ServerID)
	expectedClaimsHash, err := domain.HashNatsAccountJWTClaims(account.jwt)
	require.NoError(t, err)
	require.Equal(t, expectedClaimsHash, state.ClaimsHash)
}

func TestConnection_LookupAccountState_ShouldReturnCompleteStateForValidImport(t *testing.T) {
	op := newOperator(t)
	exportAccountKey := testutil.CreateNatsTestAccountKey()
	importAccount := newAccount(t, op, func(_ string, claims *jwt.AccountClaims) {
		claims.Imports.Add(&jwt.Import{
			Account: exportAccountKey.PublicKey,
			Subject: "foo.hello",
			Type:    jwt.Stream,
		})
	})
	exportAccount := newAccountWithKey(t, op, exportAccountKey, func(_ string, claims *jwt.AccountClaims) {
		claims.Exports.Add(&jwt.Export{
			Subject: "foo.hello",
			Type:    jwt.Stream,
		})
	})
	server, sysConn := runServer(t, op)
	require.NoError(t, applyAccountJWT(t, server, sysConn, exportAccount))
	require.NoError(t, applyAccountJWT(t, server, sysConn, importAccount))

	state, err := (&connection{conn: sysConn}).LookupAccountState(importAccount.key.PublicKey)

	require.NoError(t, err)
	require.Equal(t, domain.NatsAccountStateComplete, state.Status)
	require.Equal(t, importAccount.key.PublicKey, state.AccountID)
	require.NotEmpty(t, state.ServerID)
	require.Contains(t, state.Imports, domain.NatsAccountImport{
		AccountID:    exportAccountKey.PublicKey,
		Subject:      "foo.hello",
		LocalSubject: "foo.hello",
		Type:         "stream",
	})
}

func TestAccountClient_ConnectToDeletedAccount_ShouldReportAuthorizationFailureOnStreamLookup(t *testing.T) {
	op := newOperator(t)
	account := newAccount(t, op, nil)
	server, sysConn := runServerWithDeleteType(t, op, true)
	require.NoError(t, applyAccountJWT(t, server, sysConn, account))

	deleteClaim := jwt.NewGenericClaims(op.rootKey.PublicKey)
	deleteClaim.Data["accounts"] = []string{account.key.PublicKey}
	deleteJWT, err := deleteClaim.Encode(op.rootKey.Key)
	require.NoError(t, err)
	require.NoError(t, (&connection{conn: sysConn}).DeleteAccountJWT(deleteJWT))
	accountJWT, err := (&connection{conn: sysConn}).LookupAccountJWT(account.key.PublicKey)
	require.NoError(t, err)
	require.Empty(t, accountJWT)
	require.NoError(t, (&connection{conn: sysConn}).DeleteAccountJWT(deleteJWT))

	userCreds := newJetStreamLookupCreds(t, account, account.key.Key)
	accountConn, err := NewAccountClient(ClientOptions{}).Connect(server.ClientURL(), nil, userCreds)
	require.NoError(t, err)
	defer accountConn.Disconnect()
	requireAuthorizationViolation(t, server, accountConn)
}

// Regression for https://github.com/WirelessCar/nauth/issues/454: with strict signing key usage,
// the pre-deletion stream lookup must authenticate with credentials issued by the account signing key.
func TestAccountClient_ListAccountStreams_ShouldSucceedWithSigningKeyCreds_WhenOperatorRequiresSigningKeys(t *testing.T) {
	op := newStrictOperator(t)
	account := newAccount(t, op, nil)
	server, sysConn := runServer(t, op)
	require.NoError(t, applyAccountJWT(t, server, sysConn, account))

	accountConn, err := NewAccountClient(ClientOptions{}).Connect(server.ClientURL(), nil, newJetStreamLookupCreds(t, account, account.signKey.Key))
	require.NoError(t, err)
	defer accountConn.Disconnect()

	names, err := accountConn.ListAccountStreams()
	require.NoError(t, err)
	require.Empty(t, names)
}

// Guards the test above: it only proves something if the server really rejects identity-key creds.
func TestAccountClient_ListAccountStreams_ShouldRejectIdentityKeyCreds_WhenOperatorRequiresSigningKeys(t *testing.T) {
	op := newStrictOperator(t)
	account := newAccount(t, op, nil)
	server, sysConn := runServer(t, op)
	require.NoError(t, applyAccountJWT(t, server, sysConn, account))

	accountConn, err := NewAccountClient(ClientOptions{}).Connect(server.ClientURL(), nil, newJetStreamLookupCreds(t, account, account.key.Key))
	require.NoError(t, err)
	defer accountConn.Disconnect()
	requireAuthorizationViolation(t, server, accountConn)
}

func requireAuthorizationViolation(t *testing.T, server *natsserver.Server, accountConn outbound.NatsAccountConnection) {
	t.Helper()
	accountNatsConn := accountConn.(*connection)
	require.Eventually(t, func() bool {
		return errors.Is(accountNatsConn.conn.LastError(), nats.ErrAuthorization)
	}, 5*time.Second, 10*time.Millisecond, "expected NATS to reject the temporary user's credentials")

	names, err := accountConn.ListAccountStreams()
	require.Nil(t, names)
	require.ErrorContains(t, err, "NATS connection is unavailable (status:")
	require.ErrorContains(t, err, "cause: authentication failed: authorization violation")
	require.NotContains(t, err.Error(), server.ClientURL())
}

func TestConnection_LookupAccountState_ShouldReturnInvalidImportAfterExportIsRemoved(t *testing.T) {
	op := newOperator(t)
	exportAccountKey := testutil.CreateNatsTestAccountKey()
	importAccount := newAccount(t, op, func(_ string, claims *jwt.AccountClaims) {
		claims.Imports.Add(&jwt.Import{
			Account: exportAccountKey.PublicKey,
			Subject: "foo.hello",
			Type:    jwt.Stream,
		})
	})
	exportAccountWithExport := newAccountWithKey(t, op, exportAccountKey, func(_ string, claims *jwt.AccountClaims) {
		claims.Exports.Add(&jwt.Export{
			Subject: "foo.hello",
			Type:    jwt.Stream,
		})
	})
	exportAccountWithoutExport := newAccountWithKey(t, op, exportAccountKey, nil)
	server, sysConn := runServer(t, op)
	conn := &connection{conn: sysConn}

	require.NoError(t, applyAccountJWT(t, server, sysConn, exportAccountWithExport))
	require.NoError(t, applyAccountJWT(t, server, sysConn, importAccount))

	state, err := conn.LookupAccountState(importAccount.key.PublicKey)
	require.NoError(t, err)
	require.Contains(t, state.Imports, domain.NatsAccountImport{
		AccountID:    exportAccountKey.PublicKey,
		Subject:      "foo.hello",
		LocalSubject: "foo.hello",
		Type:         "stream",
	})

	require.NoError(t, applyAccountJWT(t, server, sysConn, exportAccountWithoutExport))
	state, err = conn.LookupAccountState(importAccount.key.PublicKey)

	require.NoError(t, err)
	// ACCOUNTZ can report complete=true after an export is removed, but the
	// retained import is runtime-invalid and must not make the account Ready.
	require.Equal(t, domain.NatsAccountStateIncomplete, state.Status)
	require.Contains(t, state.Imports, domain.NatsAccountImport{
		AccountID:    exportAccountKey.PublicKey,
		Subject:      "foo.hello",
		LocalSubject: "foo.hello",
		Type:         "stream",
		Invalid:      true,
	})
}

/* *****************************************************************
* Helpers
******************************************************************/

type operator struct {
	rootKey testutil.NatsTestOperatorKey
	// signKey is set for operators with strict signing key usage. Account JWTs are then issued by
	// this key, and every account gets a signing key that issues its user JWTs.
	signKey *testutil.NatsTestOperatorKey
	claims  *jwt.OperatorClaims
}

func newOperator(t *testing.T) operator {
	t.Helper()
	return mintOperator(t, false)
}

// newStrictOperator mirrors `nsc add operator --require-signing-keys`.
func newStrictOperator(t *testing.T) operator {
	t.Helper()
	return mintOperator(t, true)
}

func mintOperator(t *testing.T, strict bool) operator {
	t.Helper()
	opKey := testutil.CreateNatsTestOperatorKey()
	claims := jwt.NewOperatorClaims(opKey.PublicKey)
	var signKey *testutil.NatsTestOperatorKey
	if strict {
		key := testutil.CreateNatsTestOperatorKey()
		signKey = &key
		claims.SigningKeys.Add(key.PublicKey)
		claims.StrictSigningKeyUsage = true
	}
	operatorJWT, err := claims.Encode(opKey.Key)
	require.NoError(t, err)
	decodedClaims, err := jwt.DecodeOperatorClaims(operatorJWT)
	require.NoError(t, err)
	return operator{
		rootKey: opKey,
		signKey: signKey,
		claims:  decodedClaims,
	}
}

func (o operator) accountIssuer() nkeys.KeyPair {
	if o.signKey != nil {
		return o.signKey.Key
	}
	return o.rootKey.Key
}

type account struct {
	key testutil.NatsTestAccountKey
	// signKey is the account signing key, set when the operator uses strict signing key usage.
	signKey *testutil.NatsTestAccountKey
	jwt     string
}

func (a account) userIssuer() nkeys.KeyPair {
	if a.signKey != nil {
		return a.signKey.Key
	}
	return a.key.Key
}

func newAccount(t *testing.T, operator operator, configure func(accPubKey string, claims *jwt.AccountClaims)) account {
	t.Helper()
	key := testutil.CreateNatsTestAccountKey()
	return newAccountWithKey(t, operator, key, configure)
}

func newAccountWithKey(t *testing.T, operator operator, key testutil.NatsTestAccountKey, configure func(accPubKey string, claims *jwt.AccountClaims)) account {
	t.Helper()
	claims := jwt.NewAccountClaims(key.PublicKey)
	var signKey *testutil.NatsTestAccountKey
	if operator.signKey != nil {
		accountSignKey := testutil.CreateNatsTestAccountKey()
		signKey = &accountSignKey
		claims.SigningKeys.Add(accountSignKey.PublicKey)
	}
	if configure != nil {
		configure(key.PublicKey, claims)
	}
	accountJWT, err := claims.Encode(operator.accountIssuer())
	require.NoError(t, err)
	return account{
		key:     key,
		signKey: signKey,
		jwt:     accountJWT,
	}
}

func newUserCreds(t *testing.T, account account) []byte {
	t.Helper()
	user := testutil.CreateNatsTestUserKey()
	claims := jwt.NewUserClaims(user.PublicKey)
	claims.IssuerAccount = account.key.PublicKey
	userJWT, err := claims.Encode(account.userIssuer())
	require.NoError(t, err)
	creds, err := jwt.FormatUserConfig(userJWT, user.Seed)
	require.NoError(t, err)
	return creds
}

// newJetStreamLookupCreds builds the same short-lived credentials that the account manager uses
// to list an account's streams before deletion, issued by the given key.
func newJetStreamLookupCreds(t *testing.T, account account, issuer nkeys.KeyPair) domain.NatsUserCreds {
	t.Helper()
	userKey := testutil.CreateNatsTestUserKey()
	userClaims := jwt.NewUserClaims(userKey.PublicKey)
	userClaims.IssuerAccount = account.key.PublicKey
	userClaims.Expires = time.Now().Add(30 * time.Second).Unix()
	userClaims.Permissions = jwt.Permissions{
		Pub: jwt.Permission{Allow: jwt.StringList{"$JS.API.>"}},
		Sub: jwt.Permission{Allow: jwt.StringList{"_INBOX.>"}},
	}
	userJWT, err := userClaims.Encode(issuer)
	require.NoError(t, err)
	userCredsBytes, err := jwt.FormatUserConfig(userJWT, userKey.Seed)
	require.NoError(t, err)
	userCreds, err := domain.NewNatsUserCreds(userCredsBytes)
	require.NoError(t, err)
	return *userCreds
}

func newActivationToken(t *testing.T, exporterSignKey testutil.NatsTestAccountKey, importerPubKey string, subject string, exportType jwt.ExportType) string {
	t.Helper()
	claims := jwt.NewActivationClaims(importerPubKey)
	claims.ImportSubject = jwt.Subject(subject)
	claims.ImportType = exportType
	token, err := claims.Encode(exporterSignKey.Key)
	require.NoError(t, err)
	return token
}

func runServer(t *testing.T, operator operator) (*natsserver.Server, *nats.Conn) {
	return runServerWithDeleteType(t, operator, false)
}

func runServerWithDeleteType(t *testing.T, operator operator, allowAccountDelete bool) (*natsserver.Server, *nats.Conn) {
	t.Helper()

	sysAcc := newAccount(t, operator, nil)
	deleteType := natsserver.NoDelete
	if allowAccountDelete {
		deleteType = natsserver.HardDelete
	}
	resolver, err := natsserver.NewDirAccResolver(t.TempDir(), 0, time.Minute, deleteType)
	require.NoError(t, err)
	require.NoError(t, resolver.Store(sysAcc.key.PublicKey, sysAcc.jwt))

	opts := &natsserver.Options{
		Host:                  "127.0.0.1",
		Port:                  -1,
		NoLog:                 true,
		NoSigs:                true,
		DisableShortFirstPing: true,
		TrustedOperators:      []*jwt.OperatorClaims{operator.claims},
		AccountResolver:       resolver,
		SystemAccount:         sysAcc.key.PublicKey,
	}

	server, err := natsserver.NewServer(opts)
	require.NoError(t, err)
	go server.Start()
	require.True(t, server.ReadyForConnections(3*time.Second), "nats-server did not become ready in time")

	sysConn := connectWithUserCreds(t, server, newUserCreds(t, sysAcc))

	t.Cleanup(func() {
		server.Shutdown()
		server.WaitForShutdown()
		resolver.Close()
	})
	return server, sysConn
}

func applyAccountJWT(t *testing.T, server *natsserver.Server, sysConn *nats.Conn, account account) error {
	t.Helper()

	resp, err := sysConn.Request(
		fmt.Sprintf("$SYS.REQ.ACCOUNT.%s.CLAIMS.UPDATE", account.key.PublicKey),
		[]byte(account.jwt),
		2*time.Second,
	)
	require.NoError(t, err)

	var result struct {
		Data struct {
			Account string `json:"account"`
			Code    int    `json:"code"`
		} `json:"data"`
		Error struct {
			Account     string `json:"account"`
			Code        int    `json:"code"`
			Description string `json:"description"`
		} `json:"error"`
	}
	err = json.Unmarshal(resp.Data, &result)
	require.NoError(t, err)
	if result.Data.Code != 200 {
		return fmt.Errorf("failed to apply account JWT: [%d] %s", result.Error.Code, result.Error.Description)
	}
	require.Equal(t, account.key.PublicKey, result.Data.Account)
	_, err = server.LookupAccount(account.key.PublicKey)
	require.NoError(t, err)
	return nil
}

func connectWithUserCreds(t *testing.T, server *natsserver.Server, creds []byte) *nats.Conn {
	t.Helper()
	nc, err := nats.Connect(server.ClientURL(), nats.UserCredentialBytes(creds))
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	return nc
}
