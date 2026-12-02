// Copyright 2018 The Go Cloud Development Kit Authors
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

// Package drivertest provides a conformance test for implementations of
// the secrets driver.
package drivertest // import "gocloud.dev/secrets/drivertest"

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/google/go-cmp/cmp"
	"gocloud.dev/internal/testing/setup"
	"gocloud.dev/secrets"
	"gocloud.dev/secrets/driver"
)

// Harness descibes the functionality test harnesses must provide to run
// conformance tests.
type Harness interface {
	// MakeDriver returns a pair of driver.Keeper, each backed by a different key.
	MakeDriver(ctx context.Context) (driver.Keeper, driver.Keeper, error)

	// Close is called when the test is complete.
	Close()
}

// HarnessMaker describes functions that construct a harness for running tests.
// It is called exactly once per test.
type HarnessMaker func(ctx context.Context, t *testing.T) (Harness, error)

// AsTest represents a test of As functionality.
// The conformance test:
//  1. Tries to decrypt a malformed message using BeforeDecrypt as a DecryptOption, and calls
//     ErrorCheck with the error.
//  2. In record mode only, encrypts a test message using BeforeEncrypt as an EncryptOption.
type AsTest interface {
	// Name returns a descriptive name for the test.
	Name() string
	// ErrorCheck is called to allow verification of Keeper.ErrorAs.
	ErrorCheck(k *secrets.Keeper, err error) error
	// BeforeEncrypt will be passed directly to EncryptOptions as part of
	// encrypting a test message.
	BeforeEncrypt(as func(any) bool) error
	// BeforeDecrypt will be passed directly to DecryptOptions as part of
	// decrypting a test message.
	BeforeDecrypt(as func(any) bool) error
}

type verifyAsFailsOnNil struct{}

func (v verifyAsFailsOnNil) Name() string {
	return "verify As returns false when passed nil"
}

func (v verifyAsFailsOnNil) ErrorCheck(k *secrets.Keeper, err error) (ret error) {
	defer func() {
		if recover() == nil {
			ret = errors.New("want ErrorAs to panic when passed nil")
		}
	}()
	k.ErrorAs(err, nil)
	return nil
}

func (v verifyAsFailsOnNil) BeforeEncrypt(as func(any) bool) error {
	if as(nil) {
		return errors.New("want BeforeEncrypt's As to return false when passed nil")
	}
	return nil
}

func (v verifyAsFailsOnNil) BeforeDecrypt(as func(any) bool) error {
	if as(nil) {
		return errors.New("want BeforeDecrypt's As to return false when passed nil")
	}
	return nil
}

func closeWithErrorCheck(t testing.TB, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Errorf("failed to Close: %v", err)
	}
}

// RunConformanceTests runs conformance tests for driver implementations of secret management.
func RunConformanceTests(t *testing.T, newHarness HarnessMaker, asTests []AsTest) {
	t.Helper()

	t.Run("TestEncryptDecrypt", func(t *testing.T) {
		testEncryptDecrypt(t, newHarness)
	})
	t.Run("TestMultipleEncryptionsNotEqual", func(t *testing.T) {
		testMultipleEncryptionsNotEqual(t, newHarness)
	})
	t.Run("TestMultipleKeys", func(t *testing.T) {
		testMultipleKeys(t, newHarness)
	})
	t.Run("TestDecryptMalformedError", func(t *testing.T) {
		testDecryptMalformedError(t, newHarness)
	})
	t.Run("TestBeforeEncrypt", func(t *testing.T) {
		testBeforeEncrypt(t, newHarness)
	})
	t.Run("TestBeforeDecrypt", func(t *testing.T) {
		testBeforeDecrypt(t, newHarness)
	})
	asTests = append(asTests, verifyAsFailsOnNil{})
	t.Run("TestAs", func(t *testing.T) {
		for _, tc := range asTests {
			if tc.Name() == "" {
				t.Fatal("AsTest.Name is required")
			}
			t.Run(tc.Name(), func(t *testing.T) {
				testAs(t, newHarness, tc)
			})
		}
	})
}

// testEncryptDecrypt tests the functionality of encryption and decryption
func testEncryptDecrypt(t *testing.T, newHarness HarnessMaker) {
	t.Helper()

	ctx := context.Background()
	harness, err := newHarness(ctx, t)
	if err != nil {
		t.Fatal(err)
	}
	defer harness.Close()

	drv, _, err := harness.MakeDriver(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keeper := secrets.NewKeeper(drv)
	defer closeWithErrorCheck(t, keeper)

	msg := []byte("I'm a secret message!")
	encryptedMsg, err := keeper.Encrypt(ctx, msg)
	if err != nil {
		t.Fatal(err)
	}
	if cmp.Equal(msg, encryptedMsg) {
		t.Errorf("Got encrypted message %v, want it to differ from original message %v", string(msg), string(encryptedMsg))
	}
	decryptedMsg, err := keeper.Decrypt(ctx, encryptedMsg)
	if err != nil {
		t.Fatal(err)
	}
	if !cmp.Equal(msg, decryptedMsg) {
		t.Errorf("Got decrypted message %v, want it to match original message %v", string(msg), string(decryptedMsg))
	}
}

// testMultipleEncryptionsNotEqual tests that encrypting a plaintext multiple
// times with the same key works, and that the encrypted bytes are different.
func testMultipleEncryptionsNotEqual(t *testing.T, newHarness HarnessMaker) {
	t.Helper()

	ctx := context.Background()
	harness, err := newHarness(ctx, t)
	if err != nil {
		t.Fatal(err)
	}
	defer harness.Close()

	drv, _, err := harness.MakeDriver(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keeper := secrets.NewKeeper(drv)
	defer closeWithErrorCheck(t, keeper)

	msg := []byte("I'm a secret message!")
	encryptedMsg1, err := keeper.Encrypt(ctx, msg)
	if err != nil {
		t.Fatal(err)
	}
	encryptedMsg2, err := keeper.Encrypt(ctx, msg)
	if err != nil {
		t.Fatal(err)
	}
	if cmp.Equal(encryptedMsg1, encryptedMsg2) {
		t.Errorf("Got same encrypted messages from multiple encryptions %v, want them to be different", string(encryptedMsg1))
	}
	decryptedMsg, err := keeper.Decrypt(ctx, encryptedMsg1)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decryptedMsg, msg) {
		t.Errorf("got decrypted %q want %q", string(decryptedMsg), string(msg))
	}
	decryptedMsg, err = keeper.Decrypt(ctx, encryptedMsg2)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decryptedMsg, msg) {
		t.Errorf("got decrypted %q want %q", string(decryptedMsg), string(msg))
	}
}

// testMultipleKeys tests that encrypting the same text with different
// keys works, and that the encrypted bytes are different.
func testMultipleKeys(t *testing.T, newHarness HarnessMaker) {
	t.Helper()

	ctx := context.Background()
	harness, err := newHarness(ctx, t)
	if err != nil {
		t.Fatal(err)
	}
	defer harness.Close()

	drv1, drv2, err := harness.MakeDriver(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keeper1 := secrets.NewKeeper(drv1)
	defer closeWithErrorCheck(t, keeper1)
	keeper2 := secrets.NewKeeper(drv2)
	defer closeWithErrorCheck(t, keeper2)

	msg := []byte("I'm a secret message!")
	encryptedMsg1, err := keeper1.Encrypt(ctx, msg)
	if err != nil {
		t.Fatal(err)
	}
	encryptedMsg2, err := keeper2.Encrypt(ctx, msg)
	if err != nil {
		t.Fatal(err)
	}
	if cmp.Equal(encryptedMsg1, encryptedMsg2) {
		t.Errorf("Got same encrypted messages from multiple encryptions %v, want them to be different", string(encryptedMsg1))
	}

	// We cannot assert that decrypting encryptedMsg1 with keeper2 fails,
	// or that decrypting encryptedMsg2 with keeper1 fails, as Decrypt is allowed
	// to decrypt using a different key than the one given to Keeper.

	decryptedMsg, err := keeper1.Decrypt(ctx, encryptedMsg1)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decryptedMsg, msg) {
		t.Errorf("got decrypted %q want %q", string(decryptedMsg), string(msg))
	}

	decryptedMsg, err = keeper2.Decrypt(ctx, encryptedMsg2)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decryptedMsg, msg) {
		t.Errorf("got decrypted %q want %q", string(decryptedMsg), string(msg))
	}
}

// testDecryptMalformedError tests decryption returns an error when the
// ciphertext is malformed.
func testDecryptMalformedError(t *testing.T, newHarness HarnessMaker) {
	t.Helper()

	ctx := context.Background()
	harness, err := newHarness(ctx, t)
	if err != nil {
		t.Fatal(err)
	}
	defer harness.Close()

	drv, _, err := harness.MakeDriver(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keeper := secrets.NewKeeper(drv)
	defer closeWithErrorCheck(t, keeper)

	msg := []byte("I'm a secret message!")
	encryptedMsg, err := keeper.Encrypt(ctx, msg)
	if err != nil {
		t.Fatal(err)
	}
	copyEncryptedMsg := func() []byte {
		return append([]byte{}, encryptedMsg...)
	}

	l := len(encryptedMsg)
	for _, tc := range []struct {
		name      string
		malformed []byte
	}{
		{
			name:      "wrong first byte",
			malformed: append([]byte{encryptedMsg[0] + 1}, encryptedMsg[1:]...),
		},
		{
			name:      "missing second byte",
			malformed: append(copyEncryptedMsg()[:1], encryptedMsg[2:]...),
		},
		{
			name:      "wrong last byte",
			malformed: append(copyEncryptedMsg()[:l-2], encryptedMsg[l-1]-1),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := keeper.Decrypt(ctx, []byte(tc.malformed)); err == nil {
				t.Error("Got nil, want decrypt error")
			}
		})
	}
}

func testAs(t *testing.T, newHarness HarnessMaker, tc AsTest) {
	t.Helper()

	ctx := context.Background()
	harness, err := newHarness(ctx, t)
	if err != nil {
		t.Fatal(err)
	}
	defer harness.Close()

	drv, _, err := harness.MakeDriver(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keeper := secrets.NewKeeper(drv)
	defer closeWithErrorCheck(t, keeper)

	_, gotErr := keeper.DecryptWithOptions(ctx, []byte("malformed cipher message"), &secrets.DecryptOptions{
		BeforeDecrypt: tc.BeforeDecrypt,
	})
	if gotErr == nil {
		t.Error("Got nil, want decrypt error")
	}
	if err := tc.ErrorCheck(keeper, gotErr); err != nil {
		t.Error(err)
	}

	// Encrypt a test message, using the provided callback.
	// TODO(issue #3873): Remove the setup.Record check once goldens are updated.
	if *setup.Record {
		_, err = keeper.EncryptWithOptions(ctx, []byte("I'm a secret message!"), &secrets.EncryptOptions{
			BeforeEncrypt: tc.BeforeEncrypt,
		})
		if err != nil {
			t.Error(err)
		}
	}
}

// testBeforeEncrypt tests that BeforeEncrypt is called exactly once for a
// successful encrypt, and that an error returned from it aborts the encrypt.
func testBeforeEncrypt(t *testing.T, newHarness HarnessMaker) {
	t.Helper()
	// TODO(issue #3873): Remove the setup.Record check once goldens are updated.
	if !*setup.Record {
		t.Skip("replaying is not yet supported; run with -record")
	}

	ctx := context.Background()
	harness, err := newHarness(ctx, t)
	if err != nil {
		t.Fatal(err)
	}
	defer harness.Close()

	drv, _, err := harness.MakeDriver(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keeper := secrets.NewKeeper(drv)
	defer closeWithErrorCheck(t, keeper)

	msg := []byte("I'm a secret message!")

	// BeforeEncrypt must be called exactly once for a successful encrypt.
	calls := 0
	_, err = keeper.EncryptWithOptions(ctx, msg, &secrets.EncryptOptions{
		BeforeEncrypt: func(func(any) bool) error { calls++; return nil },
	})
	if err != nil {
		t.Errorf("EncryptWithOptions got unexpected error: %v", err)
	}
	if calls != 1 {
		t.Errorf("BeforeEncrypt called %d times, want 1", calls)
	}

	// An error returned from BeforeEncrypt aborts the encrypt and propagates.
	wantErr := errors.New("BeforeEncrypt failed")
	_, err = keeper.EncryptWithOptions(ctx, msg, &secrets.EncryptOptions{
		BeforeEncrypt: func(func(any) bool) error { return wantErr },
	})
	if !errors.Is(err, wantErr) {
		t.Errorf("EncryptWithOptions with failing BeforeEncrypt got %v, want %v", err, wantErr)
	}
}

// testBeforeDecrypt tests that BeforeDecrypt is called exactly once for a
// successful decrypt, and that an error returned from it aborts the decrypt.
func testBeforeDecrypt(t *testing.T, newHarness HarnessMaker) {
	t.Helper()
	// TODO(issue #3873): Remove the setup.Record check once goldens are updated.
	if !*setup.Record {
		t.Skip("replaying is not yet supported; run with -record")
	}

	ctx := context.Background()
	harness, err := newHarness(ctx, t)
	if err != nil {
		t.Fatal(err)
	}
	defer harness.Close()

	drv, _, err := harness.MakeDriver(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keeper := secrets.NewKeeper(drv)
	defer closeWithErrorCheck(t, keeper)

	encryptedMsg, err := keeper.Encrypt(ctx, []byte("I'm a secret message!"))
	if err != nil {
		t.Fatal(err)
	}

	// BeforeDecrypt must be called exactly once for a successful decrypt.
	calls := 0
	_, err = keeper.DecryptWithOptions(ctx, encryptedMsg, &secrets.DecryptOptions{
		BeforeDecrypt: func(func(any) bool) error { calls++; return nil },
	})
	if err != nil {
		t.Errorf("DecryptWithOptions got unexpected error: %v", err)
	}
	if calls != 1 {
		t.Errorf("BeforeDecrypt called %d times, want 1", calls)
	}

	// An error returned from BeforeDecrypt aborts the decrypt and propagates.
	wantErr := errors.New("BeforeDecrypt failed")
	_, err = keeper.DecryptWithOptions(ctx, encryptedMsg, &secrets.DecryptOptions{
		BeforeDecrypt: func(func(any) bool) error { return wantErr },
	})
	if !errors.Is(err, wantErr) {
		t.Errorf("DecryptWithOptions with failing BeforeDecrypt got %v, want %v", err, wantErr)
	}
}
