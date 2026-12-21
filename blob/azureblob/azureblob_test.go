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

// Disable "not used" linters.
//
//nolint:unused
package azureblob

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	azblobblob "github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/sas"

	"github.com/google/go-cmp/cmp"
	"gocloud.dev/blob"
	"gocloud.dev/blob/driver"
	"gocloud.dev/blob/drivertest"
	"gocloud.dev/gcerrors"
	"gocloud.dev/internal/testing/setup"
)

// Prerequisites for -record mode
// 1. Sign-in to your Azure Subscription at http://portal.azure.com.
//
// 2. Create a Storage Account.
//
// 3. Locate the Access Key (Primary or Secondary) under your Storage Account > Settings > Access Keys.
//
// 4. Set the environment variables AZURE_STORAGE_ACCOUNT, AZURE_STORAGE_KEY to
//    the storage account name and your access key.
//
// 5. Create a container in your Storage Account > Blob. Update the bucketName
// constant to your container name.
//
// Here is a step-by-step walkthrough using the Azure Portal
// https://docs.microsoft.com/en-us/azure/storage/blobs/storage-quickstart-blobs-portal
//
// 5. Run the tests with -record.

const (
	bucketName  = "go-cloud-bucket"
	accountName = "gocloudblobtests"
)

type harness struct {
	clientFn   func(bucketName string) (*container.Client, error)
	closer     func()
	httpClient *http.Client
}

func closeWithErrorCheck(t *testing.T, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Errorf("failed to close: %v", err)
	}
}

func newHarness(ctx context.Context, t *testing.T) (drivertest.Harness, error) {
	t.Helper()

	var key string
	if *setup.Record {
		name := os.Getenv("AZURE_STORAGE_ACCOUNT")
		if name != accountName {
			t.Fatalf("Please update the accountName constant to match your settings file so future records work (%q vs %q)", name, accountName)
		}
		key = os.Getenv("AZURE_STORAGE_KEY")
	} else {
		// In replay mode, we use fake credentials.
		key = base64.StdEncoding.EncodeToString([]byte("FAKECREDS"))
	}
	credential, err := azblob.NewSharedKeyCredential(accountName, key)
	if err != nil {
		return nil, err
	}
	httpClient, done := setup.NewAzureTestBlobClient(ctx, t)
	// Hack to work around the fact that SignedURLs for PUTs are not fully
	// portable; they require a "x-ms-blob-type" header. Intercept all
	// requests, and insert that header where needed.
	httpClient.Transport = &requestInterceptor{httpClient.Transport}
	clientOptions := container.ClientOptions{}
	clientOptions.Transport = httpClient
	serviceURL := fmt.Sprintf("https://%s.blob.core.windows.net", accountName)
	clientFn := func(bucketName string) (*container.Client, error) {
		return container.NewClientWithSharedKeyCredential(serviceURL+"/"+bucketName, credential, &clientOptions)
	}
	return &harness{clientFn: clientFn, closer: done, httpClient: httpClient}, nil
}

// requestInterceptor implements a hack for the lack of portability for
// SignedURLs for PUT. It adds the required "x-ms-blob-type" header where
// Azure requires it.
type requestInterceptor struct {
	base http.RoundTripper
}

func (ri *requestInterceptor) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPut && strings.Contains(req.URL.Path, "blob-for-signing") {
		reqClone := *req
		reqClone.Header.Add("x-ms-blob-type", "BlockBlob")
		req = &reqClone
	}
	return ri.base.RoundTrip(req)
}

// rewriteTransport rewrites request URLs to target, so that requests for the
// fake storage account are served by a local test server.
type rewriteTransport struct {
	base   http.RoundTripper
	target *url.URL
}

func (t *rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme = t.target.Scheme
	req.URL.Host = t.target.Host
	return t.base.RoundTrip(req)
}

func (h *harness) HTTPClient() *http.Client {
	return h.httpClient
}

func (h *harness) MakeDriver(ctx context.Context) (driver.Bucket, error) {
	client, err := h.clientFn(bucketName)
	if err != nil {
		return nil, err
	}
	return openBucket(client, nil)
}

func (h *harness) MakeDriverForNonexistentBucket(ctx context.Context) (driver.Bucket, error) {
	client, err := h.clientFn("bucket-does-not-exist")
	if err != nil {
		return nil, err
	}
	return openBucket(client, nil)
}

func (*harness) SupportsCopy() bool               { return true }
func (*harness) SupportsNonSlashDelimiters() bool { return true }
func (*harness) SkipDownloadAt() bool             { return true }

func (h *harness) Close() {
	h.closer()
}

func TestConformance(t *testing.T) {
	// See setup instructions above for more details.
	// Disable the conformance tests, we don't have an Azure account anymore.
	// drivertest.RunConformanceTests(t, newHarness, []drivertest.AsTest{verifyContentLanguage{}})
}

func BenchmarkAzureblob(b *testing.B) {
	name := os.Getenv("AZURE_STORAGE_ACCOUNT")
	key := os.Getenv("AZURE_STORAGE_KEY")
	credential, err := azblob.NewSharedKeyCredential(name, key)
	if err != nil {
		b.Fatal(err)
	}
	containerURL := fmt.Sprintf("https://%s.blob.core.windows.net/%s", accountName, bucketName)
	client, err := container.NewClientWithSharedKeyCredential(containerURL, credential, nil)
	if err != nil {
		b.Fatal(err)
	}
	bkt, err := OpenBucket(context.Background(), client, nil)
	if err != nil {
		b.Fatal(err)
	}
	drivertest.RunBenchmarks(b, bkt)
}

var language = "nl"

// verifyContentLanguage uses As to access the underlying Azure types and
// read/write the ContentLanguage field.
type verifyContentLanguage struct{}

func (verifyContentLanguage) Name() string {
	return "verify ContentLanguage can be written and read through As"
}

func (verifyContentLanguage) BucketCheck(b *blob.Bucket) error {
	var u *container.Client
	if !b.As(&u) {
		return errors.New("Bucket.As failed")
	}
	return nil
}

func (verifyContentLanguage) ErrorCheck(b *blob.Bucket, err error) error {
	return nil
}

func (verifyContentLanguage) BeforeRead(as func(any) bool) error {
	var u *azblob.DownloadStreamOptions
	if !as(&u) {
		return fmt.Errorf("BeforeRead As failed to get %T", u)
	}
	return nil
}

func (verifyContentLanguage) BeforeWrite(as func(any) bool) error {
	var azOpts *azblob.UploadStreamOptions
	if !as(&azOpts) {
		return errors.New("Writer.As failed")
	}
	azOpts.HTTPHeaders.BlobContentLanguage = &language
	return nil
}

func (verifyContentLanguage) BeforeCopy(as func(any) bool) error {
	var co *azblobblob.StartCopyFromURLOptions
	if !as(&co) {
		return errors.New("BeforeCopy.As failed")
	}
	return nil
}

func (verifyContentLanguage) BeforeDelete(as func(any) bool) error {
	var azOpts *azblobblob.DeleteOptions
	if !as(&azOpts) {
		return errors.New("BeforeDelete.As failed")
	}
	return nil
}

func (verifyContentLanguage) BeforeList(as func(any) bool) error {
	var azOpts *container.ListBlobsHierarchyOptions
	if !as(&azOpts) {
		return errors.New("BeforeList.As failed")
	}
	return nil
}

func (verifyContentLanguage) BeforeSign(as func(any) bool) error {
	var azOpts *sas.BlobPermissions
	if !as(&azOpts) {
		return errors.New("BeforeSign.As failed")
	}
	return nil
}

func (verifyContentLanguage) AttributesCheck(attrs *blob.Attributes) error {
	var resp azblobblob.GetPropertiesResponse
	if !attrs.As(&resp) {
		return errors.New("Attributes.As returned false")
	}
	if got := *resp.ContentLanguage; got != language {
		return fmt.Errorf("got %q want %q", got, language)
	}
	return nil
}

func (verifyContentLanguage) ReaderCheck(r *blob.Reader) error {
	var resp azblobblob.DownloadStreamResponse
	if !r.As(&resp) {
		return errors.New("Reader.As returned false")
	}
	if got := *resp.ContentLanguage; got != language {
		return fmt.Errorf("got %q want %q", got, language)
	}
	return nil
}

func (verifyContentLanguage) ListObjectCheck(o *blob.ListObject) error {
	if o.IsDir {
		var prefix container.BlobPrefix
		if !o.As(&prefix) {
			return errors.New("ListObject.As for dir returned false")
		}
		return nil
	}
	var item container.BlobItem
	if !o.As(&item) {
		return errors.New("ListObject.As for object returned false")
	}
	if got := *item.Properties.ContentLanguage; got != language {
		return fmt.Errorf("got %q want %q", got, language)
	}
	return nil
}

func TestOpenBucket(t *testing.T) {
	tests := []struct {
		description string
		nilClient   bool
		accountName string
		want        string
		wantErr     bool
	}{
		{
			description: "nil client results in error",
			nilClient:   true,
			accountName: "myaccount",
			wantErr:     true,
		},
		{
			description: "success",
			accountName: "myaccount",
			want:        "foo",
		},
	}

	ctx := context.Background()
	for _, test := range tests {
		t.Run(test.description, func(t *testing.T) {
			var client *container.Client
			var err error
			if !test.nilClient {
				client, err = container.NewClientWithNoCredential("", nil)
				if err != nil {
					t.Fatal(err)
				}
			}
			// Create portable type.
			b, err := OpenBucket(ctx, client, nil)
			if b != nil {
				defer closeWithErrorCheck(t, b)
			}
			if (err != nil) != test.wantErr {
				t.Errorf("got err %v want error %v", err, test.wantErr)
			}
		})
	}
}

func TestWriterCloseCommitError(t *testing.T) {
	// A server that accepts the whole request body and then rejects the
	// upload with the error Azure Storage returns for a failed
	// If-None-Match precondition.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("x-ms-error-code", "BlobAlreadyExists")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, "<?xml version=\"1.0\" encoding=\"utf-8\"?><Error><Code>BlobAlreadyExists</Code></Error>")
	}))
	defer srv.Close()

	target, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	client, err := container.NewClientWithNoCredential(
		"https://myaccount.blob.core.windows.net/mycontainer",
		&container.ClientOptions{
			ClientOptions: azcore.ClientOptions{
				Transport: &http.Client{Transport: &rewriteTransport{base: http.DefaultTransport, target: target}},
			},
		})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	b, err := OpenBucket(ctx, client, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, b)

	// Write a blob with IfNotExist set: the server accepts the body, then
	// fails the commit, so the error can only surface from Close.
	w, err := b.NewWriter(ctx, "writer-commit-error-blob", &blob.WriterOptions{
		ContentType: "text/plain",
		IfNotExist:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("hello world")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err == nil {
		t.Fatal("got nil error, want BlobAlreadyExists")
	} else if code := gcerrors.Code(err); code != gcerrors.FailedPrecondition {
		t.Errorf("got error code %v, want FailedPrecondition", code)
	}
}

func TestOpenerFromEnv(t *testing.T) {
	tests := []struct {
		accountName       string
		accountKey        string
		sasToken          string
		connectionString  string
		connectionString2 string
		domain            string
		protocol          string
		isCDN             bool
		isLocalEmulator   bool

		want     *credInfoT
		wantOpts *ServiceURLOptions
	}{
		{
			// Shared key.
			accountName: "myaccount",
			accountKey:  "fakecreds",
			want: &credInfoT{
				CredType:    credTypeSharedKey,
				AccountName: "myaccount",
				AccountKey:  "fakecreds",
			},
			wantOpts: &ServiceURLOptions{
				AccountName: "myaccount",
			},
		},
		{
			// SAS Token.
			accountName: "myaccount",
			sasToken:    "a-sas-token",
			want: &credInfoT{
				CredType:    credTypeSASViaNone,
				AccountName: "myaccount",
			},
			wantOpts: &ServiceURLOptions{
				AccountName: "myaccount",
				SASToken:    "a-sas-token",
			},
		},
		{
			// Connection string.
			accountName:      "myaccount",
			connectionString: "a-connection-string",
			want: &credInfoT{
				CredType:         credTypeConnectionString,
				AccountName:      "myaccount",
				ConnectionString: "a-connection-string",
			},
			wantOpts: &ServiceURLOptions{
				AccountName: "myaccount",
			},
		},
		{
			// Connection string provides default protocol and account name.
			connectionString: "DefaultEndpointsProtocol=https;AccountName=another-account",
			want: &credInfoT{
				CredType:         credTypeConnectionString,
				ConnectionString: "DefaultEndpointsProtocol=https;AccountName=another-account",
			},
			wantOpts: &ServiceURLOptions{
				AccountName: "another-account",
				Protocol:    "https",
			},
		},
		{
			// Alternate connection string.
			accountName:       "myaccount",
			connectionString2: "a-connection-string",
			want: &credInfoT{
				CredType:         credTypeConnectionString,
				AccountName:      "myaccount",
				ConnectionString: "a-connection-string",
			},
			wantOpts: &ServiceURLOptions{
				AccountName: "myaccount",
			},
		},
		{
			// Default.
			accountName: "anotheraccount",
			want: &credInfoT{
				CredType:    credTypeDefault,
				AccountName: "anotheraccount",
			},
			wantOpts: &ServiceURLOptions{
				AccountName: "anotheraccount",
			},
		},
		{
			// Setting protocol and domain.
			accountName: "myaccount",
			protocol:    "http",
			domain:      "foo.bar.com",
			want: &credInfoT{
				CredType:    credTypeDefault,
				AccountName: "myaccount",
			},
			wantOpts: &ServiceURLOptions{
				AccountName:   "myaccount",
				Protocol:      "http",
				StorageDomain: "foo.bar.com",
			},
		},
		{
			// Local emulator.
			accountName:     "myaccount",
			isLocalEmulator: true,
			want: &credInfoT{
				CredType:    credTypeDefault,
				AccountName: "myaccount",
			},
			wantOpts: &ServiceURLOptions{
				AccountName:     "myaccount",
				IsLocalEmulator: true,
			},
		},
	}
	for _, test := range tests {
		t.Setenv("AZURE_STORAGE_ACCOUNT", test.accountName)
		t.Setenv("AZURE_STORAGE_KEY", test.accountKey)
		t.Setenv("AZURE_STORAGE_SAS_TOKEN", test.sasToken)
		t.Setenv("AZURE_STORAGE_CONNECTION_STRING", test.connectionString)
		t.Setenv("AZURE_STORAGEBLOB_CONNECTIONSTRING", test.connectionString2)
		t.Setenv("AZURE_STORAGE_DOMAIN", test.domain)
		t.Setenv("AZURE_STORAGE_PROTOCOL", test.protocol)
		if test.isCDN {
			t.Setenv("AZURE_STORAGE_IS_CDN", "true")
		} else {
			t.Setenv("AZURE_STORAGE_IS_CDN", "")
		}
		if test.isLocalEmulator {
			t.Setenv("AZURE_STORAGE_IS_LOCAL_EMULATOR", "true")
		} else {
			t.Setenv("AZURE_STORAGE_IS_LOCAL_EMULATOR", "")
		}

		got := newCredInfoFromEnv()
		if diff := cmp.Diff(got, test.want); diff != "" {
			t.Errorf("unexpected diff in credInfo: %s", diff)
		}
		gotOpts := NewDefaultServiceURLOptions()
		if diff := cmp.Diff(gotOpts, test.wantOpts); diff != "" {
			t.Errorf("unexpected diff in Options: %s", diff)
		}

	}
}

func TestNewServiceURL(t *testing.T) {
	AllowedStorageDomains["mylocalemulator"] = true
	tests := []struct {
		opts             ServiceURLOptions
		query            url.Values
		want             ServiceURL
		wantErrOverrides bool
		wantErrURL       bool
	}{
		{
			// Unknown query parameter.
			opts: ServiceURLOptions{
				AccountName: "myaccount",
			},
			query: url.Values{
				"foo": {"bar"},
			},
			wantErrOverrides: true,
		},
		{
			// Duplicate query parameter.
			opts: ServiceURLOptions{
				AccountName: "myaccount",
			},
			query: url.Values{
				"domain": {"blob.core.usgovcloudapi.net", "blob.core.windows.net"},
			},
			wantErrOverrides: true,
		},
		{
			// Missing account name.
			opts:       ServiceURLOptions{},
			wantErrURL: true,
		},
		{
			// Account name set in the query
			opts: ServiceURLOptions{},
			query: url.Values{
				"storage_account": {"testaccount"},
			},
			want: "https://testaccount.blob.core.windows.net",
		},
		{
			// Basic working case.
			opts: ServiceURLOptions{
				AccountName: "myaccount",
			},
			want: "https://myaccount.blob.core.windows.net",
		},
		{
			// SASToken.
			opts: ServiceURLOptions{
				AccountName: "myaccount",
				SASToken:    "my-sas-token",
			},
			want: "https://myaccount.blob.core.windows.net?my-sas-token",
		},
		{
			// Setting domain from ServiceURLOptions.
			opts: ServiceURLOptions{
				AccountName:   "myaccount",
				StorageDomain: "blob.core.usgovcloudapi.net",
			},
			want: "https://myaccount.blob.core.usgovcloudapi.net",
		},
		{
			// Setting domain from the URL.
			opts: ServiceURLOptions{
				AccountName:   "myaccount",
				StorageDomain: "overridden",
			},
			query: url.Values{
				"domain": {"blob.core.usgovcloudapi.net"},
			},
			want: "https://myaccount.blob.core.usgovcloudapi.net",
		},
		{
			// Setting protocol from ServiceURLOptions.
			opts: ServiceURLOptions{
				AccountName:     "myaccount",
				Protocol:        "http",
				StorageDomain:   "localhost",
				IsLocalEmulator: true,
			},
			want: "http://localhost/myaccount",
		},
		{
			// Setting protocol from the URL.
			opts: ServiceURLOptions{
				AccountName:   "myaccount",
				Protocol:      "https",
				StorageDomain: "localhost",
			},
			query: url.Values{
				"protocol": {"http"},
				"localemu": {"true"},
			},
			want: "http://localhost/myaccount",
		},
		{
			// Setting IsCDN from ServiceURLOptions.
			opts: ServiceURLOptions{
				AccountName: "myaccount",
				IsCDN:       true,
			},
			want: "https://blob.core.windows.net",
		},
		{
			// Setting IsCDN from the URL.
			opts: ServiceURLOptions{
				AccountName: "myaccount",
			},
			query: url.Values{
				"cdn": {"true"},
			},
			want: "https://blob.core.windows.net",
		},
		{
			// Local emulator, missing http protocol.
			opts: ServiceURLOptions{
				AccountName:     "myaccount",
				StorageDomain:   "localhost:10001",
				IsLocalEmulator: true,
			},
			wantErrURL: true,
		},
		{
			// Local emulator, non-loopback domain.
			opts: ServiceURLOptions{
				AccountName:     "myaccount",
				StorageDomain:   "localhost:10001@example.com",
				IsLocalEmulator: true,
				Protocol:        "http",
			},
			wantErrURL: true,
		},
		{
			// Local emulator, explicit through ServiceURLOptions.
			opts: ServiceURLOptions{
				AccountName:     "myaccount",
				StorageDomain:   "localhost:8080",
				Protocol:        "http",
				IsLocalEmulator: true,
			},
			want: "http://localhost:8080/myaccount",
		},
		{
			// Local emulator, explicit through URL parameter.
			opts: ServiceURLOptions{
				AccountName:   "myaccount",
				StorageDomain: "127.0.0.1:8080",
			},
			query: url.Values{
				"localemu": {"true"},
				"protocol": {"http"},
			},
			want: "http://127.0.0.1:8080/myaccount",
		},
		{
			// Local emulator, non-bare URL with encoded "/".
			opts: ServiceURLOptions{
				AccountName:   "myaccount",
				StorageDomain: "attacker.example%2F.localhost",
			},
			query: url.Values{
				"localemu": {"true"},
				"protocol": {"http"},
			},
			wantErrURL: true,
		},
		{
			// Local emulator, non-bare URL with encoded "?".
			opts: ServiceURLOptions{
				AccountName:   "myaccount",
				StorageDomain: "attacker.example%3F.localhost",
			},
			query: url.Values{
				"localemu": {"true"},
				"protocol": {"http"},
			},
			wantErrURL: true,
		},
		{
			// Local emulator, non-bare URL with encoded "#".
			opts: ServiceURLOptions{
				AccountName:   "myaccount",
				StorageDomain: "attacker.example%23.localhost",
			},
			query: url.Values{
				"localemu": {"true"},
				"protocol": {"http"},
			},
			wantErrURL: true,
		},
	}

	for _, test := range tests {
		opts, err := test.opts.withOverrides(test.query)
		if (err != nil) != test.wantErrOverrides {
			t.Fatalf("(%v, %v): withOverrides got err %v want error %v", test.opts, test.query, err, test.wantErrOverrides)
		}
		if err != nil {
			continue
		}
		got, err := NewServiceURL(opts)
		if (err != nil) != test.wantErrURL {
			t.Fatalf("(%v, %v): NewServiceURL got err %v result URL %q, want error %v", test.opts, test.query, err, got, test.wantErrURL)
		}
		if got != test.want {
			t.Errorf("(%v, %v): got %q want %q", test.opts, test.query, got, test.want)
		}
	}
}

func TestOpenBucketFromURL(t *testing.T) {
	t.Setenv("AZURE_STORAGE_ACCOUNT", "myaccount")
	t.Setenv("AZURE_STORAGE_KEY", "bXlrZXk=") // mykey base64 encoded

	tests := []struct {
		URL     string
		WantErr bool
	}{
		// OK.
		{"azblob://mybucket", false},
		// With storage domain.
		{"azblob://mybucket?domain=blob.core.usgovcloudapi.net", false},
		// With duplicate storage domain.
		{"azblob://mybucket?domain=blob.core.usgovcloudapi.net&domain=blob.core.windows.net", true},
		// With protocol.
		{"azblob://mybucket?domain=localhost&protocol=http&localemu=true", false},
		// With invalid protocol.
		{"azblob://mybucket?protocol=ftp", true},
		// With Account.
		{"azblob://mybucket?storage_account=test", false},
		// With invalid Account.
		{"azblob://mybucket?storage_account=test.com", true},
		// With CDN.
		{"azblob://mybucket?cdn=true", false},
		// With invalid CDN.
		{"azblob://mybucket?cdn=42", true},
		// With local emulator.
		{"azblob://mybucket?localemu=true&protocol=http&domain=localhost:8080", false},
		// With invalid localemu value.
		{"azblob://mybucket?localemu=42", true},
		// With invalid local emulator protocol (implicit).
		{"azblob://mybucket?localemu=true&domain=localhost", true},
		// With invalid local emulator protocol (explicit).
		{"azblob://mybucket?localemu=true&protcol=https&domain=localhost", true},
		// With invalid local emulator domain.
		{"azblob://mybucket?localemu=true&protcol=http&domain=example.com", true},
		// Invalid parameter.
		{"azblob://mybucket?param=value", true},
	}

	ctx := context.Background()
	for _, test := range tests {
		b, err := blob.OpenBucket(ctx, test.URL)
		if b != nil {
			defer closeWithErrorCheck(t, b)
		}
		if (err != nil) != test.WantErr {
			t.Errorf("%s: got error %v, want error %v", test.URL, err, test.WantErr)
		}
	}
}

// closeCountingTransport counts how many response bodies are closed.
type closeCountingTransport struct {
	base   http.RoundTripper
	closed atomic.Int32
}

func (t *closeCountingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err == nil {
		resp.Body = &countingBody{ReadCloser: resp.Body, closed: &t.closed}
	}
	return resp, err
}

type countingBody struct {
	io.ReadCloser
	closed *atomic.Int32
}

func (b *countingBody) Close() error {
	b.closed.Add(1)
	return b.ReadCloser.Close()
}

func TestZeroLengthReadClosesBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		_, _ = io.WriteString(w, "hello world")
	}))
	defer srv.Close()

	target, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	rt := &closeCountingTransport{base: &rewriteTransport{base: http.DefaultTransport, target: target}}
	client, err := container.NewClientWithNoCredential(
		"https://myaccount.blob.core.windows.net/mycontainer",
		&container.ClientOptions{
			ClientOptions: azcore.ClientOptions{
				Transport: &http.Client{Transport: rt},
			},
		})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	b, err := OpenBucket(ctx, client, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, b)

	r, err := b.NewRangeReader(ctx, "mykey", 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if got := rt.closed.Load(); got != 1 {
		t.Errorf("closed %d response bodies, want 1", got)
	}
}

func TestConfigureHTTPTransport(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	t.Setenv("AZURE_STORAGE_ACCOUNT", "myaccount")
	t.Setenv("AZURE_STORAGE_KEY", "")
	t.Setenv("AZURE_STORAGE_SAS_TOKEN", "sv=2020-02-10")
	t.Setenv("AZURE_STORAGE_CONNECTION_STRING", "")
	t.Setenv("AZURE_STORAGEBLOB_CONNECTIONSTRING", "")

	var configured, dials atomic.Int32
	var gotScheme string
	var gotMaxIdle int
	mux := new(blob.URLMux)
	mux.RegisterBucket(Scheme, new(lazyOpener))
	mux.SetOptions(&blob.URLOpenerOptions{
		ConfigureHTTPTransport: func(scheme string, tr *http.Transport) {
			configured.Add(1)
			gotScheme = scheme
			gotMaxIdle = tr.MaxIdleConnsPerHost
			tr.MaxIdleConnsPerHost = 64
			dial := tr.DialContext
			tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				dials.Add(1)
				return dial(ctx, network, addr)
			}
		},
	})
	srvURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// Open two buckets to check they share the transport.
	for _, name := range []string{"container1", "container2"} {
		b, err := mux.OpenBucket(ctx, "azblob://"+name+"?localemu=true&protocol=http&domain="+srvURL.Host)
		if err != nil {
			t.Fatal(err)
		}
		defer closeWithErrorCheck(t, b)
		// The server answers 404; only the request path matters here.
		_, _ = b.Exists(ctx, "key")
	}

	if got := configured.Load(); got != 1 {
		t.Errorf("ConfigureHTTPTransport called %d times, want 1", got)
	}
	if gotScheme != Scheme {
		t.Errorf("ConfigureHTTPTransport got scheme %q, want %q", gotScheme, Scheme)
	}
	if want := http.DefaultTransport.(*http.Transport).MaxIdleConnsPerHost; gotMaxIdle != want {
		t.Errorf("transport passed to ConfigureHTTPTransport has MaxIdleConnsPerHost %d, want http.DefaultTransport's %d", gotMaxIdle, want)
	}
	if got := http.DefaultTransport.(*http.Transport).MaxIdleConnsPerHost; got == 64 {
		t.Error("http.DefaultTransport was modified")
	}
	if got := requests.Load(); got < 2 {
		t.Errorf("server got %d requests, want at least 2", got)
	}
	if dials.Load() == 0 {
		t.Error("requests did not go through the configured transport")
	}
}

// wrappedTransport is an http.RoundTripper that is not an *http.Transport.
type wrappedTransport struct{ http.RoundTripper }

func TestConfigureHTTPTransportNotHTTPTransport(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	t.Setenv("AZURE_STORAGE_ACCOUNT", "myaccount")
	t.Setenv("AZURE_STORAGE_KEY", "")
	t.Setenv("AZURE_STORAGE_SAS_TOKEN", "sv=2020-02-10")
	t.Setenv("AZURE_STORAGE_CONNECTION_STRING", "")
	t.Setenv("AZURE_STORAGEBLOB_CONNECTIONSTRING", "")

	orig := http.DefaultTransport
	http.DefaultTransport = wrappedTransport{orig}
	t.Cleanup(func() { http.DefaultTransport = orig })

	opener := new(lazyOpener)
	mux := new(blob.URLMux)
	mux.RegisterBucket(Scheme, opener)
	mux.SetOptions(&blob.URLOpenerOptions{
		ConfigureHTTPTransport: func(string, *http.Transport) {
			t.Error("ConfigureHTTPTransport called, want it skipped")
		},
	})
	srvURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	b, err := mux.OpenBucket(ctx, "azblob://container?localemu=true&protocol=http&domain="+srvURL.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, b)
	// The server answers 404; only the request path matters here.
	_, _ = b.Exists(ctx, "key")
	if requests.Load() == 0 {
		t.Error("server got no requests, want the Azure SDK's default transport to reach it")
	}
}

func TestCopyPollError(t *testing.T) {
	tests := []struct {
		name       string
		headErrors int
		// headStatus and headCode describe each failed GetProperties.
		headStatus int
		headCode   string
		// defaultRetry keeps the SDK's default retry policy, which doesn't retry 404.
		defaultRetry bool
		wantErr      bool
		// wantCode, if set, is the gcerrors code Copy should return.
		wantCode gcerrors.ErrorCode
		// wantHeads, if set, is the number of GetProperties calls.
		wantHeads int32
	}{
		{name: "a failed poll is retried", headErrors: 1, headStatus: http.StatusServiceUnavailable, headCode: "ServerBusy", wantHeads: 2},
		{name: "three failed polls return the error", headErrors: 3, headStatus: http.StatusServiceUnavailable, headCode: "ServerBusy", wantErr: true, wantHeads: 3},
		{name: "destination deleted during the copy", headErrors: 3, headStatus: http.StatusNotFound, headCode: "BlobNotFound", defaultRetry: true, wantErr: true, wantCode: gcerrors.NotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// A server where the copy starts as pending and the first
			// headErrors GetProperties calls fail. Any later
			// GetProperties reports that the copy succeeded.
			var heads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodPut:
					w.Header().Set("x-ms-copy-id", "copy-id")
					w.Header().Set("x-ms-copy-status", "pending")
					w.WriteHeader(http.StatusAccepted)
				case http.MethodHead:
					if int(heads.Add(1)) <= tc.headErrors {
						w.Header().Set("x-ms-error-code", tc.headCode)
						w.WriteHeader(tc.headStatus)
						return
					}
					w.Header().Set("x-ms-copy-status", "success")
					w.WriteHeader(http.StatusOK)
				default:
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			defer srv.Close()

			target, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			clientOpts := azcore.ClientOptions{
				Transport: &http.Client{Transport: &rewriteTransport{base: http.DefaultTransport, target: target}},
			}
			if !tc.defaultRetry {
				// Let each failed GetProperties reach Copy.
				clientOpts.Retry = policy.RetryOptions{MaxRetries: -1}
			}
			client, err := container.NewClientWithNoCredential(
				"https://myaccount.blob.core.windows.net/mycontainer",
				&container.ClientOptions{ClientOptions: clientOpts})
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			b, err := OpenBucket(ctx, client, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer closeWithErrorCheck(t, b)

			err = b.Copy(ctx, "dst", "src", nil)
			if tc.wantErr {
				var rErr *azcore.ResponseError
				if !b.ErrorAs(err, &rErr) || rErr.StatusCode != tc.headStatus {
					t.Fatalf("got error %v, want the GetProperties error with status %d", err, tc.headStatus)
				}
				if tc.wantCode != gcerrors.OK {
					if got := gcerrors.Code(err); got != tc.wantCode {
						t.Errorf("got error code %v, want %v", got, tc.wantCode)
					}
				}
			} else if err != nil {
				t.Fatalf("got error %v, want nil", err)
			}
			if tc.wantHeads != 0 {
				if got := heads.Load(); got != tc.wantHeads {
					t.Errorf("got %d GetProperties calls, want %d", got, tc.wantHeads)
				}
			}
		})
	}
}
