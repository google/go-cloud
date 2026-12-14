// Copyright 2019 The Go Cloud Development Kit Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package azurekeyvault

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azkeys"
	"github.com/google/go-cmp/cmp"
	"gocloud.dev/internal/testing/setup"
	"gocloud.dev/internal/useragent"
	"gocloud.dev/secrets"
	"gocloud.dev/secrets/driver"
	"gocloud.dev/secrets/drivertest"
)

// Prerequisites for --record mode
//
// 1. Sign-in to your Azure Subscription at http://portal.azure.com.
//
// 2. Create a KeyVault, see
// https://docs.microsoft.com/en-us/azure/key-vault/quick-create-portal.
//
// 3. Choose an authentication model. This test uses Service Principal, see
// https://docs.microsoft.com/en-us/rest/api/azure/index#register-your-client-application-with-azure-ad.
// For documentation on acceptable auth models, see
// https://docs.microsoft.com/en-us/azure/key-vault/key-vault-whatis.
//
// 4. Set your environment variables depending on the auth model selection.
// Modify helper initEnv() as needed.
// For Service Principal, please set the following, see
// https://docs.microsoft.com/en-us/go/azure/azure-sdk-go-authorization.
//
// - AZURE_TENANT_ID: Go to "Azure Active Directory", then "Properties". The
//     "Directory ID" property is your AZURE_TENANT_ID.
// - AZURE_CLIENT_ID: Go to "Azure Active Directory", then "App Registrations",
//     then "View all applications". The "Application ID" column shows your
//     AZURE_CLIENT_ID.
// - AZURE_CLIENT_SECRET: Click on the application from the previous step,
//     then "Settings" and then "Keys". Create a key and use it as your
//     AZURE_CLIENT_SECRET. Make sure to save the value as it's hidden after
//     the initial creation.
// - AZURE_ENVIRONMENT: (optional).
// - AZURE_AD_RESOURCE: (optional).
//
// 5. Create/Import a Key. This can be done in the Azure Portal under "Key vaults".
//
// 6. Update constants below to match your Azure KeyVault settings.

const (
	keyID1 = "https://go-cdk.vault.azure.net/keys/test1"
	keyID2 = "https://go-cdk.vault.azure.net/keys/test2"
)

type harness struct {
	clientMaker ClientMakerT
	close       func()
}

func (h *harness) MakeDriver(ctx context.Context) (driver.Keeper, driver.Keeper, error) {
	keeper1, err := openKeeper(h.clientMaker, keyID1, nil)
	if err != nil {
		return nil, nil, err
	}
	keeper2, err := openKeeper(h.clientMaker, keyID2, nil)
	if err != nil {
		return nil, nil, err
	}
	return keeper1, keeper2, nil
}

func (h *harness) Close() {
	h.close()
}

type dummyToken struct{}

func (*dummyToken) GetToken(ctx context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{}, nil
}

func newHarness(ctx context.Context, t *testing.T) (drivertest.Harness, error) {
	t.Helper()

	httpClient, done := setup.NewAzureKeyVaultTestClient(ctx, t)
	clientMaker := func(keyVaultURI string) (*azkeys.Client, error) {
		var creds azcore.TokenCredential
		var err error
		if *setup.Record {
			initEnv(t)
			creds, err = azidentity.NewEnvironmentCredential(nil)
		} else {
			creds = &dummyToken{}
		}
		if err != nil {
			return nil, err
		}
		return azkeys.NewClient(keyVaultURI, creds, &azkeys.ClientOptions{
			ClientOptions: policy.ClientOptions{
				Transport: httpClient,
				Telemetry: policy.TelemetryOptions{
					ApplicationID: useragent.AzureUserAgentPrefix("secrets"),
				},
			},
		})
	}
	return &harness{
		clientMaker: clientMaker,
		close:       done,
	}, nil
}

func initEnv(t *testing.T) {
	// For Client Credentials authorization, set AZURE_TENANT_ID, AZURE_CLIENT_ID, AZURE_CLIENT_SECRET
	// For Client Certificate and Azure Managed Service Identity, see doc below for help
	// https://github.com/Azure/azure-sdk-for-go
	if os.Getenv("AZURE_TENANT_ID") == "" ||
		os.Getenv("AZURE_CLIENT_ID") == "" ||
		os.Getenv("AZURE_CLIENT_SECRET") == "" {
		log.Fatal("Missing environment for recording tests, set AZURE_TENANT_ID, AZURE_CLIENT_ID and AZURE_CLIENT_SECRET")
	}
	t.Setenv("AZURE_ENVIRONMENT", "AzurePublicCloud")
	t.Setenv("AZURE_AD_RESOURCE", "https://vault.azure.net")
}

func TestConformance(t *testing.T) {
	drivertest.RunConformanceTests(t, newHarness, []drivertest.AsTest{verifyAs{}})
}

type verifyAs struct{}

func (v verifyAs) Name() string {
	return "verify As function"
}

func (v verifyAs) ErrorCheck(k *secrets.Keeper, err error) error {
	var e *azcore.ResponseError
	if !k.ErrorAs(err, &e) {
		return errors.New("Keeper.ErrorAs failed")
	}
	if !errors.As(err, &e) {
		return errors.New("errors.As failed")
	}
	return nil
}

func (v verifyAs) BeforeEncrypt(as func(any) bool) error {
	var p *azkeys.KeyOperationParameters
	if !as(&p) {
		return errors.New("BeforeEncrypt.As failed")
	}
	return nil
}

func (v verifyAs) BeforeDecrypt(as func(any) bool) error {
	var p *azkeys.KeyOperationParameters
	if !as(&p) {
		return errors.New("BeforeDecrypt.As failed")
	}
	return nil
}

// Key Vault-specific tests.

func dummyClientMaker(s string) (*azkeys.Client, error) {
	return &azkeys.Client{}, nil
}

func TestOpenKeeper(t *testing.T) {
	tests := []struct {
		URL     string
		WantErr bool
	}{
		// OK.
		{"azurekeyvaultdummy://mykeyvault.vault.azure.net/keys/mykey/myversion", false},
		// No version -> OK.
		{"azurekeyvaultdummy://mykeyvault.vault.azure.net/keys/mykey", false},
		// Setting algorithm query param -> OK.
		{"azurekeyvaultdummy://mykeyvault.vault.azure.net/keys/mykey/myversion?algorithm=RSA-OAEP", false},
		// Invalid query parameter.
		{"azurekeyvaultdummy://mykeyvault.vault.azure.net/keys/mykey/myversion?param=value", true},
		// Missing key vault name.
		{"azurekeyvaultdummy:///vault.azure.net/keys/mykey/myversion", true},
		// Missing "keys".
		{"azurekeyvaultdummy://mykeyvault.vault.azure.net/mykey/myversion", true},
	}

	secrets.DefaultURLMux().RegisterKeeper(Scheme+"dummy", &URLOpener{ClientMaker: dummyClientMaker})
	ctx := context.Background()
	for _, test := range tests {
		keeper, err := secrets.OpenKeeper(ctx, test.URL)
		if (err != nil) != test.WantErr {
			t.Errorf("%s: got error %v, want error %v", test.URL, err, test.WantErr)
		}
		if err == nil {
			if err = keeper.Close(); err != nil {
				t.Errorf("%s: got error during close: %v", test.URL, err)
			}
		}
	}
}

func TestOptionsAreCopied(t *testing.T) {
	const keyID = "https://mykeyvault.vault.azure.net/keys/mykey"

	// The opener's options don't change when a URL sets the algorithm.
	opener := &URLOpener{ClientMaker: dummyClientMaker}
	u, err := url.Parse("azurekeyvault://mykeyvault.vault.azure.net/keys/mykey?algorithm=RSA1_5")
	if err != nil {
		t.Fatal(err)
	}
	keeper, err := opener.OpenKeeperURL(context.Background(), u)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = keeper.Close() }()
	if got := opener.Options.Algorithm; got != "" {
		t.Errorf("opener.Options.Algorithm changed to %q, want it unset", got)
	}

	// The keeper doesn't change when the caller changes its options.
	opts := &KeeperOptions{Algorithm: azkeys.EncryptionAlgorithmRSAOAEP}
	k, err := openKeeper(dummyClientMaker, keyID, opts)
	if err != nil {
		t.Fatal(err)
	}
	opts.Algorithm = azkeys.EncryptionAlgorithmRSA15
	if got, want := k.options.Algorithm, azkeys.EncryptionAlgorithmRSAOAEP; got != want {
		t.Errorf("keeper algorithm changed to %q, want %q", got, want)
	}
}

// fakeCred is a credential that always returns the same token.
type fakeCred struct{}

func (fakeCred) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "t", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

// algRecorder is a fake Key Vault that records the algorithm and operation of each request.
type algRecorder struct {
	algs []string
	ops  []string
}

func (r *algRecorder) Do(req *http.Request) (*http.Response, error) {
	resp := &http.Response{Request: req, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"kid":"k","value":"AA"}`))}
	if req.Header.Get("Authorization") == "" {
		resp.StatusCode = http.StatusUnauthorized
		resp.Header.Set("WWW-Authenticate", `Bearer authorization="https://login.microsoftonline.com/tenant", resource="https://vault.azure.net"`)
		return resp, nil
	}
	var body struct{ Alg string }
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		return nil, err
	}
	r.algs = append(r.algs, body.Alg)
	r.ops = append(r.ops, path.Base(req.URL.Path))
	resp.StatusCode = http.StatusOK
	return resp, nil
}

func TestURLAlgorithmAppliesToOneKeeper(t *testing.T) {
	ctx := context.Background()
	rec := &algRecorder{}
	opener := &URLOpener{ClientMaker: func(uri string) (*azkeys.Client, error) {
		return azkeys.NewClient(uri, fakeCred{}, &azkeys.ClientOptions{
			ClientOptions:                        policy.ClientOptions{Transport: rec},
			DisableChallengeResourceVerification: true,
		})
	}}
	for _, s := range []string{
		"azurekeyvault://mykeyvault.vault.azure.net/keys/mykey?algorithm=RSA1_5",
		"azurekeyvault://mykeyvault.vault.azure.net/keys/mykey",
	} {
		u, err := url.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		keeper, err := opener.OpenKeeperURL(ctx, u)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := keeper.Encrypt(ctx, []byte("x")); err != nil {
			t.Fatal(err)
		}
		_ = keeper.Close()
	}
	// The second URL has no algorithm, so it gets the default.
	want := []string{"RSA1_5", "RSA-OAEP-256"}
	if diff := cmp.Diff(want, rec.algs); diff != "" {
		t.Errorf("encrypt algorithms (-want +got):\n%s", diff)
	}
}

func TestKeyWrapAlgorithmsUseWrapKey(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		Alg     string
		WantOps []string
	}{
		{"", []string{"encrypt", "decrypt"}},
		{"RSA-OAEP-256", []string{"encrypt", "decrypt"}},
		{"A256GCM", []string{"encrypt", "decrypt"}},
		{"A128KW", []string{"wrapkey", "unwrapkey"}},
		{"A192KW", []string{"wrapkey", "unwrapkey"}},
		{"A256KW", []string{"wrapkey", "unwrapkey"}},
		{"CKM_AES_KEY_WRAP", []string{"wrapkey", "unwrapkey"}},
		{"CKM_AES_KEY_WRAP_PAD", []string{"wrapkey", "unwrapkey"}},
	}
	for _, test := range tests {
		t.Run(test.Alg, func(t *testing.T) {
			rec := &algRecorder{}
			opener := &URLOpener{ClientMaker: func(uri string) (*azkeys.Client, error) {
				return azkeys.NewClient(uri, fakeCred{}, &azkeys.ClientOptions{
					ClientOptions:                        policy.ClientOptions{Transport: rec},
					DisableChallengeResourceVerification: true,
				})
			}}
			s := "azurekeyvault://mykeyvault.vault.azure.net/keys/mykey"
			if test.Alg != "" {
				s += "?algorithm=" + test.Alg
			}
			u, err := url.Parse(s)
			if err != nil {
				t.Fatal(err)
			}
			keeper, err := opener.OpenKeeperURL(ctx, u)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = keeper.Close() }()
			if _, err := keeper.Encrypt(ctx, []byte("x")); err != nil {
				t.Fatal(err)
			}
			if _, err := keeper.Decrypt(ctx, []byte("x")); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(test.WantOps, rec.ops); diff != "" {
				t.Errorf("operations (-want +got):\n%s", diff)
			}
		})
	}
}

func TestKeyIDRE(t *testing.T) {
	testCases := []struct {
		// input
		keyID string

		// output
		keyVaultURI string
		keyName     string
		keyVersion  string
	}{
		{
			keyID:       keyID1,
			keyVaultURI: "https://go-cdk.vault.azure.net/",
			keyName:     "test1",
		},
		{
			keyID:       keyID2,
			keyVaultURI: "https://go-cdk.vault.azure.net/",
			keyName:     "test2",
		},
		{
			keyID:       "https://mykeyvault.vault.azure.net/keys/mykey/myversion",
			keyVaultURI: "https://mykeyvault.vault.azure.net/",
			keyName:     "mykey",
			keyVersion:  "myversion",
		},
		{
			keyID:       "https://mykeyvault.vault.usgovcloudapi.net/keys/mykey/myversion",
			keyVaultURI: "https://mykeyvault.vault.usgovcloudapi.net/",
			keyName:     "mykey",
			keyVersion:  "myversion",
		},
		{
			keyID:       "https://mykeyvault.vault.region01.external.com/keys/mykey/myversion",
			keyVaultURI: "https://mykeyvault.vault.region01.external.com/",
			keyName:     "mykey",
			keyVersion:  "myversion",
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.keyID, func(t *testing.T) {
			k, err := openKeeper(dummyClientMaker, testCase.keyID, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := k.Close(); err != nil {
					t.Errorf("failed to Close: %v", err)
				}
			}()

			if k.keyVaultURI != testCase.keyVaultURI {
				t.Errorf("got key vault URI %s, want key vault URI %s", k.keyVaultURI, testCase.keyVaultURI)
			}

			if k.keyName != testCase.keyName {
				t.Errorf("got key name %s, want key name %s", k.keyName, testCase.keyName)
			}

			if k.keyVersion != testCase.keyVersion {
				t.Errorf("got key version %s, want key version %s", k.keyVersion, testCase.keyVersion)
			}
		})
	}
}

func TestBeforeEncryptChangesAreSent(t *testing.T) {
	rec := &algRecorder{}
	clientMaker := func(uri string) (*azkeys.Client, error) {
		return azkeys.NewClient(uri, fakeCred{}, &azkeys.ClientOptions{
			ClientOptions:                        policy.ClientOptions{Transport: rec},
			DisableChallengeResourceVerification: true,
		})
	}
	keeper, err := OpenKeeper(clientMaker, "https://mykeyvault.vault.azure.net/keys/mykey", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = keeper.Close() }()
	ctx := context.Background()

	setAlg := func(alg azkeys.EncryptionAlgorithm) func(func(any) bool) error {
		return func(as func(any) bool) error {
			var p *azkeys.KeyOperationParameters
			if !as(&p) {
				return errors.New("BeforeEncrypt.As failed")
			}
			*p.Algorithm = alg
			return nil
		}
	}

	tests := []struct {
		Alg     azkeys.EncryptionAlgorithm
		WantAlg string
		WantOp  string
	}{
		// OK.
		{azkeys.EncryptionAlgorithmRSA15, "RSA1_5", "encrypt"},
		// No hook, so the keeper's algorithm is sent.
		{"", "RSA-OAEP-256", "encrypt"},
		// A key wrap algorithm set by the hook is sent to WrapKey.
		{azkeys.EncryptionAlgorithmA256KW, "A256KW", "wrapkey"},
	}
	for _, test := range tests {
		var opts *secrets.EncryptOptions
		if test.Alg != "" {
			opts = &secrets.EncryptOptions{BeforeEncrypt: setAlg(test.Alg)}
		}
		if _, err := keeper.EncryptWithOptions(ctx, []byte("hello"), opts); err != nil {
			t.Fatal(err)
		}
		if got := rec.algs[len(rec.algs)-1]; got != test.WantAlg {
			t.Errorf("Alg %q: sent alg %q, want %q", test.Alg, got, test.WantAlg)
		}
		if got := rec.ops[len(rec.ops)-1]; got != test.WantOp {
			t.Errorf("Alg %q: sent to %q, want %q", test.Alg, got, test.WantOp)
		}
	}
}

func TestBeforeDecryptChangesAreSent(t *testing.T) {
	rec := &algRecorder{}
	clientMaker := func(uri string) (*azkeys.Client, error) {
		return azkeys.NewClient(uri, fakeCred{}, &azkeys.ClientOptions{
			ClientOptions:                        policy.ClientOptions{Transport: rec},
			DisableChallengeResourceVerification: true,
		})
	}
	keeper, err := OpenKeeper(clientMaker, "https://mykeyvault.vault.azure.net/keys/mykey", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = keeper.Close() }()
	ctx := context.Background()

	setAlg := func(alg azkeys.EncryptionAlgorithm) func(func(any) bool) error {
		return func(as func(any) bool) error {
			var p *azkeys.KeyOperationParameters
			if !as(&p) {
				return errors.New("BeforeDecrypt.As failed")
			}
			*p.Algorithm = alg
			return nil
		}
	}

	tests := []struct {
		Alg     azkeys.EncryptionAlgorithm
		WantAlg string
	}{
		// OK.
		{azkeys.EncryptionAlgorithmRSA15, "RSA1_5"},
		// No hook, so the keeper's algorithm is sent.
		{"", "RSA-OAEP-256"},
	}
	for _, test := range tests {
		var opts *secrets.DecryptOptions
		if test.Alg != "" {
			opts = &secrets.DecryptOptions{BeforeDecrypt: setAlg(test.Alg)}
		}
		if _, err := keeper.DecryptWithOptions(ctx, []byte("ciphertext"), opts); err != nil {
			t.Fatal(err)
		}
		if got := rec.algs[len(rec.algs)-1]; got != test.WantAlg {
			t.Errorf("Alg %q: sent alg %q, want %q", test.Alg, got, test.WantAlg)
		}
	}
}
