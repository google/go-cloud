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

package awskms

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/aws/smithy-go"
	"github.com/google/go-cmp/cmp"
	"gocloud.dev/internal/testing/setup"
	"gocloud.dev/secrets"
	"gocloud.dev/secrets/driver"
	"gocloud.dev/secrets/drivertest"
)

const (
	keyID1 = "alias/test-secrets"
	keyID2 = "alias/test-secrets2"
	region = "us-east-2"
)

type harness struct {
	client *kms.Client
	close  func()
}

func (h *harness) MakeDriver(ctx context.Context) (driver.Keeper, driver.Keeper, error) {
	return &keeper{keyID: keyID1, client: h.client}, &keeper{keyID: keyID2, client: h.client}, nil
}

func (h *harness) Close() {
	h.close()
}

// Lists all existing aliases in the account, to see if we need to create one.
func listExistingAliases(ctx context.Context, client *kms.Client) (map[string]bool, error) {
	existing := map[string]bool{}
	var nextMarker *string
	for {
		resp, err := client.ListAliases(ctx, &kms.ListAliasesInput{Marker: nextMarker})
		if err != nil {
			return nil, fmt.Errorf("failed to list aliases: %w", err)
		}
		for _, alias := range resp.Aliases {
			existing[*alias.AliasName] = true
		}
		if !resp.Truncated {
			break
		}
		nextMarker = resp.NextMarker
	}
	return existing, nil
}

func createKey(ctx context.Context, client *kms.Client, keyID string) error {
	createKeyResult, err := client.CreateKey(ctx, &kms.CreateKeyInput{})
	if err != nil {
		return fmt.Errorf("failed to create key %q: %w", keyID, err)
	}
	if _, err := client.CreateAlias(ctx, &kms.CreateAliasInput{
		AliasName:   aws.String(keyID),
		TargetKeyId: createKeyResult.KeyMetadata.KeyId,
	}); err != nil {
		return fmt.Errorf("failed to create alias for key %q: %w", keyID, err)
	}
	return nil
}

func newHarness(ctx context.Context, t *testing.T) (drivertest.Harness, error) {
	t.Helper()

	cfg, _, done, _ := setup.NewAWSv2Config(ctx, t, region, false)
	client := kms.NewFromConfig(cfg)

	// Create the keys we need if they don't exist.
	existing, err := listExistingAliases(ctx, client)
	if err != nil {
		return nil, err
	}
	if !existing[keyID1] {
		if err := createKey(ctx, client, keyID1); err != nil {
			return nil, err
		}
	}
	if !existing[keyID2] {
		if err := createKey(ctx, client, keyID2); err != nil {
			return nil, err
		}
	}
	return &harness{
		client: client,
		close:  done,
	}, nil
}

func TestConformance(t *testing.T) {
	drivertest.RunConformanceTests(t, newHarness, []drivertest.AsTest{verifyAs{}})
}

type verifyAs struct {
}

func (v verifyAs) Name() string {
	return "verify As function"
}

func (v verifyAs) ErrorCheck(k *secrets.Keeper, err error) error {
	var e smithy.APIError
	if !k.ErrorAs(err, &e) {
		return errors.New("Keeper.ErrorAs failed")
	}
	if !errors.As(err, &e) {
		return errors.New("errors.As failed")
	}
	code := e.ErrorCode()
	want := (&types.InvalidCiphertextException{}).ErrorCode()
	if code != want {
		return fmt.Errorf("got %q, want %q", code, want)
	}
	return nil
}

func (v verifyAs) BeforeEncrypt(as func(any) bool) error {
	var in *kms.EncryptInput
	if !as(&in) {
		return errors.New("BeforeEncrypt.As failed")
	}
	return nil
}

func (v verifyAs) BeforeDecrypt(as func(any) bool) error {
	var in *kms.DecryptInput
	if !as(&in) {
		return errors.New("BeforeDecrypt.As failed")
	}
	return nil
}

// KMS-specific tests.

func TestEncryptionContext(t *testing.T) {
	tests := []struct {
		Existing map[string]string
		URL      string
		WantErr  bool
		Want     map[string]string
	}{
		// None before or after.
		{nil, "http://foo", false, nil},
		// New parameter.
		{nil, "http://foo?context_foo=bar", false, map[string]string{"foo": "bar"}},
		// 2 new parameters.
		{nil, "http://foo?context_foo=bar&context_abc=baz", false, map[string]string{"foo": "bar", "abc": "baz"}},
		// Multiple values.
		{nil, "http://foo?context_foo=bar&context_foo=baz", true, nil},
		// Existing, no new.
		{map[string]string{"foo": "bar"}, "http://foo", false, map[string]string{"foo": "bar"}},
		// No-conflict merge.
		{map[string]string{"foo": "bar"}, "http://foo?context_abc=baz", false, map[string]string{"foo": "bar", "abc": "baz"}},
		// Overwrite merge.
		{map[string]string{"foo": "bar"}, "http://foo?context_foo=baz", false, map[string]string{"foo": "baz"}},
	}
	for _, test := range tests {
		t.Run(fmt.Sprintf("existing %v URL %v", test.Existing, test.URL), func(t *testing.T) {
			opts := KeeperOptions{
				EncryptionContext: test.Existing,
			}
			u, err := url.Parse(test.URL)
			if err != nil {
				t.Fatal(err)
			}
			err = addEncryptionContextFromURLParams(&opts, u.Query())
			if (err != nil) != test.WantErr {
				t.Fatalf("got err %v, want error? %v", err, test.WantErr)
			}
			if diff := cmp.Diff(opts.EncryptionContext, test.Want); diff != "" {
				t.Errorf("diff %v", diff)
			}
		})
	}
}

func TestOpenKeeper(t *testing.T) {
	tests := []struct {
		URL     string
		WantErr bool
	}{
		// OK, by alias.
		{"awskms://alias/my-key", false},
		// OK, by ARN with empty Host.
		{"awskms:///arn:aws:kms:us-east-1:932528106278:alias/gocloud-test", false},
		// OK, by ARN with empty Host.
		{"awskms:///arn:aws:kms:us-east-1:932528106278:key/8be0dcc5-da0a-4164-a99f-649015e344b5", false},
		// OK, overriding region.
		{"awskms://alias/my-key?region=us-west1", false},
		// OK, adding EncryptionContext.
		{"awskms://alias/my-key?context_abc=foo&context_def=bar", false},
		// Multiple values for an EncryptionContext.
		{"awskms://alias/my-key?context_abc=foo&context_abc=bar", true},
		// Unknown parameter.
		{"awskms://alias/my-key?param=value", true},
	}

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

func TestEncryptionContextWithOptions(t *testing.T) {
	// TODO(issue #3873): Remove the setup.Record check once goldens are updated.
	if !*setup.Record {
		t.Skip("replaying is not yet supported; run with -record against a real account")
	}
	ctx := context.Background()
	h, err := newHarness(ctx, t)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	client := h.(*harness).client

	beforeEncrypt := func(v string) func(func(any) bool) error {
		return func(as func(any) bool) error {
			var in *kms.EncryptInput
			if !as(&in) {
				return errors.New("BeforeEncrypt.As failed")
			}
			if in.EncryptionContext == nil {
				in.EncryptionContext = map[string]string{}
			}
			in.EncryptionContext["record"] = v
			return nil
		}
	}
	beforeDecrypt := func(v string) func(func(any) bool) error {
		return func(as func(any) bool) error {
			var in *kms.DecryptInput
			if !as(&in) {
				return errors.New("BeforeDecrypt.As failed")
			}
			if in.EncryptionContext == nil {
				in.EncryptionContext = map[string]string{}
			}
			in.EncryptionContext["record"] = v
			return nil
		}
	}

	tests := []struct {
		KeeperContext  string
		EncryptContext string
		DecryptContext string
		WantErr        bool
	}{
		// OK.
		{"", "record-1", "record-1", false},
		// Different context.
		{"", "record-1", "record-2", true},
		// Context on encrypt only.
		{"", "record-1", "", true},
		// Context on decrypt only.
		{"", "", "record-1", true},
		// OK, keeper context only.
		{"keeper", "", "", false},
		// OK, per-call context overrides the keeper context.
		{"keeper", "record-1", "record-1", false},
		// Per-call context overrides the keeper context on encrypt only.
		{"keeper", "record-1", "", true},
		// Per-call context overrides the keeper context on decrypt only.
		{"keeper", "", "record-1", true},
	}
	secret := []byte("a secret")
	for _, test := range tests {
		var keeperOpts *KeeperOptions
		if test.KeeperContext != "" {
			keeperOpts = &KeeperOptions{EncryptionContext: map[string]string{"record": test.KeeperContext}}
		}
		k := OpenKeeper(client, keyID1, keeperOpts)
		defer closeWithErrorCheck(t, k)

		var encryptOpts *secrets.EncryptOptions
		if test.EncryptContext != "" {
			encryptOpts = &secrets.EncryptOptions{BeforeEncrypt: beforeEncrypt(test.EncryptContext)}
		}
		encryptedSecret, err := k.EncryptWithOptions(ctx, secret, encryptOpts)
		if err != nil {
			t.Fatalf("%+v: failed to encrypt: %v", test, err)
		}

		var decryptOpts *secrets.DecryptOptions
		if test.DecryptContext != "" {
			decryptOpts = &secrets.DecryptOptions{BeforeDecrypt: beforeDecrypt(test.DecryptContext)}
		}
		got, err := k.DecryptWithOptions(ctx, encryptedSecret, decryptOpts)
		if (err != nil) != test.WantErr {
			t.Errorf("%+v: got error %v, want error %v", test, err, test.WantErr)
		}
		if err == nil && string(got) != string(secret) {
			t.Errorf("%+v: got %q, want %q", test, got, secret)
		}
	}
}

func TestEncryptionContextIsCopied(t *testing.T) {
	ctx := context.Background()
	encryptionContext := map[string]string{"record": "keeper"}
	k := OpenKeeper(nil, keyID1, &KeeperOptions{EncryptionContext: encryptionContext})
	defer closeWithErrorCheck(t, k)
	errStop := errors.New("stop before sending")

	_, err := k.EncryptWithOptions(ctx, []byte("a secret"), &secrets.EncryptOptions{
		BeforeEncrypt: func(as func(any) bool) error {
			var in *kms.EncryptInput
			if !as(&in) {
				return errors.New("BeforeEncrypt.As failed")
			}
			in.EncryptionContext["record"] = "X"
			return errStop
		},
	})
	if !errors.Is(err, errStop) {
		t.Fatal(err)
	}
	if got := encryptionContext["record"]; got != "keeper" {
		t.Errorf("BeforeEncrypt changed the keeper EncryptionContext to %q", got)
	}

	_, err = k.DecryptWithOptions(ctx, []byte("ciphertext"), &secrets.DecryptOptions{
		BeforeDecrypt: func(as func(any) bool) error {
			var in *kms.DecryptInput
			if !as(&in) {
				return errors.New("BeforeDecrypt.As failed")
			}
			in.EncryptionContext["record"] = "X"
			return errStop
		},
	})
	if !errors.Is(err, errStop) {
		t.Fatal(err)
	}
	if got := encryptionContext["record"]; got != "keeper" {
		t.Errorf("BeforeDecrypt changed the keeper EncryptionContext to %q", got)
	}
}

func closeWithErrorCheck(t *testing.T, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Errorf("failed to Close: %v", err)
	}
}
