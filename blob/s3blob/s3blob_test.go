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

package s3blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awscfg "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	gcaws "gocloud.dev/aws"
	"gocloud.dev/blob"
	"gocloud.dev/blob/driver"
	"gocloud.dev/blob/drivertest"
	"gocloud.dev/gcerrors"
	"gocloud.dev/internal/testing/setup"
)

// These constants record the region & bucket used for the last --record.
// If you want to use --record mode,
// 1. Create a bucket in your AWS project from the S3 management console.
//
//	https://s3.console.aws.amazon.com/s3/home.
//
// 2. Update this constant to your bucket name.
// TODO(issue #300): Use Terraform to provision a bucket, and get the bucket
//
//	name from the Terraform output instead (saving a copy of it for replay).
const (
	bucketName = "go-cloud-testing-2"
	region     = "us-west-1"
)

func closeWithErrorCheck(t *testing.T, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Errorf("failed to close: %v", err)
	}
}

type harness struct {
	client *s3.Client
	opts   *Options
	rt     http.RoundTripper
	closer func()
}

func newHarness(ctx context.Context, t *testing.T) (drivertest.Harness, error) {
	t.Helper()

	cfg, rt, done, _ := setup.NewAWSv2Config(ctx, t, region, false)
	return &harness{client: s3.NewFromConfig(cfg), opts: nil, rt: rt, closer: done}, nil
}

func newHarnessUsingLegacyList(ctx context.Context, t *testing.T) (drivertest.Harness, error) {
	t.Helper()

	cfg, rt, done, _ := setup.NewAWSv2Config(ctx, t, region, false)
	return &harness{client: s3.NewFromConfig(cfg), opts: &Options{UseLegacyList: true}, rt: rt, closer: done}, nil
}

func (h *harness) HTTPClient() *http.Client {
	return &http.Client{Transport: h.rt}
}

func (h *harness) MakeDriver(ctx context.Context) (driver.Bucket, error) {
	return openBucket(ctx, h.client, bucketName, h.opts)
}

func (h *harness) MakeDriverForNonexistentBucket(ctx context.Context) (driver.Bucket, error) {
	return openBucket(ctx, h.client, "go-cdk-bucket-does-not-exist", h.opts)
}

func (*harness) SupportsCopy() bool               { return true }
func (*harness) SupportsNonSlashDelimiters() bool { return true }

// TODO(rvangent): Clean up once we have an S3 account and can update goldens.
func (*harness) SkipDownloadAt() bool { return true }

func (h *harness) Close() {
	h.closer()
}

func TestEscapeKey(t *testing.T) {
	tests := []struct {
		key, want string
	}{
		{"categories/but-god.../index.html", "categories/but-god.../index.html"},
		{"folder../file.txt", "folder../file.txt"},
		{"some/path.../nested/file.json", "some/path.../nested/file.json"},
		{"../file.txt", "..__0x2f__file.txt"},
		{"a/../b", "a/..__0x2f__b"},
		{"a/../../b", "a/..__0x2f__..__0x2f__b"},
	}
	for _, tc := range tests {
		if got := escapeKey(tc.key); got != tc.want {
			t.Errorf("escapeKey(%q) = %q, want %q", tc.key, got, tc.want)
		}
		if got := unescapeKey(escapeKey(tc.key)); got != tc.key {
			t.Errorf("unescapeKey(escapeKey(%q)) = %q, want %q", tc.key, got, tc.key)
		}
	}
}

func TestConformance(t *testing.T) {
	drivertest.RunConformanceTests(t, newHarness, []drivertest.AsTest{verifyContentLanguage{usingLegacyList: false}})
}

func TestConformanceUsingLegacyList(t *testing.T) {
	drivertest.RunConformanceTests(t, newHarnessUsingLegacyList, []drivertest.AsTest{verifyContentLanguage{usingLegacyList: true}})
}

func BenchmarkS3blob(b *testing.B) {
	ctx := context.Background()
	cfg, err := awscfg.LoadDefaultConfig(ctx)
	if err != nil {
		b.Fatal(err)
	}
	client := s3.NewFromConfig(cfg)
	bkt, err := OpenBucket(ctx, client, bucketName, nil)
	if err != nil {
		b.Fatal(err)
	}
	drivertest.RunBenchmarks(b, bkt)
}

const language = "nl"

// verifyContentLanguage uses As to access the underlying AWS types and
// read/write the ContentLanguage field.
type verifyContentLanguage struct {
	usingLegacyList bool
}

func (verifyContentLanguage) Name() string {
	return "verify ContentLanguage can be written and read through As"
}

func (v verifyContentLanguage) BucketCheck(b *blob.Bucket) error {
	var client *s3.Client
	if !b.As(&client) {
		return errors.New("Bucket.As failed")
	}
	return nil
}

func (v verifyContentLanguage) ErrorCheck(b *blob.Bucket, err error) error {
	var e smithy.APIError
	if !b.ErrorAs(err, &e) {
		return errors.New("blob.ErrorAs failed")
	}
	if !errors.As(err, &e) {
		return errors.New("error.As failed")
	}
	return nil
}

func (v verifyContentLanguage) BeforeRead(as func(any) bool) error {
	var (
		req  *s3.GetObjectInput
		opts *[]func(*s3.Options)
	)
	if !as(&req) || !as(&opts) {
		return errors.New("BeforeRead As failed")
	}
	return nil
}

func (v verifyContentLanguage) BeforeWrite(as func(any) bool) error {
	var (
		req *transfermanager.UploadObjectInput
		tm  *transfermanager.Client
	)
	if !as(&req) || !as(&tm) {
		return errors.New("Writer.As failed")
	}
	req.ContentLanguage = aws.String(language)
	return nil
}

func (v verifyContentLanguage) BeforeCopy(as func(any) bool) error {
	var in *s3.CopyObjectInput
	if !as(&in) {
		return errors.New("BeforeCopy.As failed")
	}
	return nil
}

func (v verifyContentLanguage) BeforeDelete(as func(any) bool) error {
	var in *s3.DeleteObjectInput
	if !as(&in) {
		return errors.New("BeforeDelete.As failed")
	}
	return nil
}

func (v verifyContentLanguage) BeforeList(as func(any) bool) error {
	if v.usingLegacyList {
		var req *s3.ListObjectsInput
		if !as(&req) {
			return errors.New("List.As failed")
		}
	} else {
		var (
			list *s3.ListObjectsV2Input
			opts *[]func(*s3.Options)
		)
		if !as(&list) || !as(&opts) {
			return errors.New("List.As failed")
		}
		return nil
	}
	return nil
}

func (v verifyContentLanguage) BeforeSign(as func(any) bool) error {
	var (
		get *s3.GetObjectInput
		put *s3.PutObjectInput
		del *s3.DeleteObjectInput
	)
	if as(&get) || as(&put) || as(&del) {
		return nil
	}
	return errors.New("BeforeSign.As failed")
}

func (v verifyContentLanguage) AttributesCheck(attrs *blob.Attributes) error {
	var hoo s3.HeadObjectOutput
	if !attrs.As(&hoo) {
		return errors.New("Attributes.As returned false")
	}
	if got := *hoo.ContentLanguage; got != language {
		return fmt.Errorf("got %q want %q", got, language)
	}
	return nil
}

func (v verifyContentLanguage) ReaderCheck(r *blob.Reader) error {
	var goo s3.GetObjectOutput
	if !r.As(&goo) {
		return errors.New("Reader.As returned false")
	}
	if got := *goo.ContentLanguage; got != language {
		return fmt.Errorf("got %q want %q", got, language)
	}
	return nil
}

func (v verifyContentLanguage) ListObjectCheck(o *blob.ListObject) error {
	if o.IsDir {
		var commonPrefix types.CommonPrefix
		if !o.As(&commonPrefix) {
			return errors.New("ListObject.As for directory returned false")
		}
		return nil
	}
	var obj types.Object
	if !o.As(&obj) {
		return errors.New("ListObject.As for object returned false")
	}
	if obj.Key == nil || o.Key != *obj.Key {
		return errors.New("ListObject.As for object returned a different item")
	}
	return nil
}

func TestOpenBucket(t *testing.T) {
	tests := []struct {
		description string
		bucketName  string
		nilClient   bool
		want        string
		wantErr     bool
	}{
		{
			description: "empty bucket name results in error",
			wantErr:     true,
		},
		{
			description: "nil client results in error",
			bucketName:  "foo",
			nilClient:   true,
			wantErr:     true,
		},
		{
			description: "success",
			bucketName:  "foo",
			want:        "foo",
		},
	}

	ctx := context.Background()
	for _, test := range tests {
		t.Run(test.description, func(t *testing.T) {
			var client *s3.Client
			if !test.nilClient {
				cfg, _, done, _ := setup.NewAWSv2Config(ctx, t, region, false)
				defer done()
				client = s3.NewFromConfig(cfg)
			}

			// Create driver impl.
			drv, err := openBucket(ctx, client, test.bucketName, nil)
			if (err != nil) != test.wantErr {
				t.Errorf("got err %v want error %v", err, test.wantErr)
			}
			if err == nil && drv != nil && drv.name != test.want {
				t.Errorf("got %q want %q", drv.name, test.want)
			}

			// Create portable type.
			b, err := OpenBucket(ctx, client, test.bucketName, nil)
			if b != nil {
				defer closeWithErrorCheck(t, b)
			}
			if (err != nil) != test.wantErr {
				t.Errorf("got err %v want error %v", err, test.wantErr)
			}
		})
	}
}

func TestOpenBucketFromURL(t *testing.T) {
	tests := []struct {
		URL     string
		WantErr bool
	}{
		// OK.
		{"s3://mybucket", false},
		// OK, setting region.
		{"s3://mybucket?region=us-west1", false},
		// OK, use KMS Server Side Encryption
		{"s3://mybucket?ssetype=aws:kms&kmskeyid=arn:aws:us-east-1:12345:key/1-a-2-b", false},
		// OK, use S3 Transfer acceleration and dual stack endpoints
		{"s3://mybucket?accelerate=true&dualstack=true", false},
		// OK, use FIPS endpoints
		{"s3://mybucket?fips=true", false},
		// OK, use S3 Transfer accleration and dual stack endpoints
		{"s3://mybucket?accelerate=true&dualstack=true", false},
		// OK, use use_path_style
		{"s3://mybucket?use_path_style=true", false},
		// OK, use s3ForcePathStyle
		{"s3://mybucket?s3ForcePathStyle=true", false},
		// OK, use disable_https
		{"s3://mybucket?disable_https=true", false},
		// OK, use FIPS endpoints
		{"s3://mybucket?fips=true", false},
		// OK, use anonymous.
		{"s3://mybucket?anonymous=true", false},
		// OK, use request checksum calculation when_supported
		{"s3://mybucket?request_checksum_calculation=when_supported", false},
		// OK, use request checksum calculation when_required
		{"s3://mybucket?request_checksum_calculation=when_required", false},
		// OK, use response checksum validation when_supported
		{"s3://mybucket?response_checksum_validation=when_supported", false},
		// OK, use response checksum validation when_required
		{"s3://mybucket?response_checksum_validation=when_required", false},
		// OK, use both checksum parameters
		{"s3://mybucket?request_checksum_calculation=when_required&response_checksum_validation=when_supported", false},
		// OK, case insensitive checksum parameters
		{"s3://mybucket?request_checksum_calculation=WHEN_SUPPORTED&response_checksum_validation=When_Required", false},
		// Invalid request checksum value
		{"s3://mybucket?request_checksum_calculation=invalid", true},
		// Invalid response checksum value
		{"s3://mybucket?response_checksum_validation=invalid", true},
		// Empty request checksum value
		{"s3://mybucket?request_checksum_calculation=", true},
		// Empty response checksum value
		{"s3://mybucket?response_checksum_validation=", true},
		// Invalid accelerate
		{"s3://mybucket?accelerate=bogus", true},
		// Invalid FIPS
		{"s3://mybucket?fips=bogus", true},
		// Invalid dualstack
		{"s3://mybucket?dualstack=bad", true},
		// Invalid ssetype
		{"s3://mybucket?ssetype=aws:notkmsoraes&kmskeyid=arn:aws:us-east-1:12345:key/1-a-2-b", true},
		// Invalid parameter together with a valid one.
		{"s3://mybucket?profile=main&param=value", true},
		// Invalid use_path_style
		{"s3://mybucket?usePathStyle=bad", true},
		// Invalid disable_https
		{"s3://mybucket?usePathStyle=bad", true},
		// Invalid parameter.
		{"s3://mybucket?param=value", true},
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

func TestChecksumConfigurationPassthrough(t *testing.T) {
	// Test that checksum configuration from URL parameters is properly passed through
	// to the S3 bucket options
	tests := []struct {
		name                           string
		url                            string
		wantRequestChecksumCalculation aws.RequestChecksumCalculation
		wantErr                        bool
	}{
		{
			name:                           "request checksum when_supported",
			url:                            "s3://mybucket?request_checksum_calculation=when_supported",
			wantRequestChecksumCalculation: aws.RequestChecksumCalculationWhenSupported,
		},
		{
			name:                           "request checksum when_required",
			url:                            "s3://mybucket?request_checksum_calculation=when_required",
			wantRequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		},
		{
			name:                           "case insensitive",
			url:                            "s3://mybucket?request_checksum_calculation=WHEN_SUPPORTED",
			wantRequestChecksumCalculation: aws.RequestChecksumCalculationWhenSupported,
		},
		{
			name:    "invalid value",
			url:     "s3://mybucket?request_checksum_calculation=invalid",
			wantErr: true,
		},
	}

	ctx := context.Background()
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Parse the URL to extract the bucket name and query parameters
			u, err := url.Parse(test.url)
			if err != nil {
				t.Fatalf("failed to parse URL: %v", err)
			}

			// Create a mock AWS config with the query parameters
			cfg, err := awscfg.LoadDefaultConfig(ctx)
			if err != nil {
				t.Fatalf("failed to load AWS config: %v", err)
			}

			// Apply URL parameters to the config
			cfg, err = gcaws.V2ConfigFromURLParams(ctx, u.Query())
			if (err != nil) != test.wantErr {
				t.Errorf("got err %v want error %v", err, test.wantErr)
				return
			}
			if err != nil {
				return
			}

			// Create URLOpener to test the integration
			opener := &URLOpener{}
			bucket, err := opener.OpenBucketURL(ctx, u)
			if err != nil {
				t.Fatalf("failed to open bucket: %v", err)
			}
			defer closeWithErrorCheck(t, bucket)

			// Verify that the checksum configuration was applied
			// We can't directly access the internal bucket struct, but we can verify
			// that the configuration was applied to the AWS config
			if cfg.RequestChecksumCalculation != test.wantRequestChecksumCalculation {
				t.Errorf("got RequestChecksumCalculation %v, want %v",
					cfg.RequestChecksumCalculation, test.wantRequestChecksumCalculation)
			}
		})
	}
}

func TestRequestChecksumCalculation(t *testing.T) {
	ctx := context.Background()
	for description, enumValue := range map[string]aws.RequestChecksumCalculation{
		"WhenRequired":  aws.RequestChecksumCalculationWhenRequired,
		"WhenSupported": aws.RequestChecksumCalculationWhenSupported} {
		t.Run(description, func(t *testing.T) {

			key := "checksum-calc-" + description
			keyValue := "anything"

			h, err := newHarness(ctx, t)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()

			h.(*harness).opts = &Options{RequestChecksumCalculation: enumValue}
			drv, err := h.MakeDriver(ctx)
			if err != nil {
				t.Fatal(err)
			}
			b := blob.NewBucket(drv)
			defer closeWithErrorCheck(t, b)
			if err := b.WriteAll(ctx, key, []byte(keyValue), nil); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := b.Delete(ctx, key); err != nil {
					t.Errorf("failed to delete key %q: %v", key, err)
				}
			}()
		})
	}

}

func TestErrorCode(t *testing.T) {
	tests := []struct {
		code string
		want gcerrors.ErrorCode
	}{
		{"NoSuchKey", gcerrors.NotFound},
		{"PreconditionFailed", gcerrors.FailedPrecondition},
		{"ConditionalRequestConflict", gcerrors.FailedPrecondition},
		{"AccessDenied", gcerrors.PermissionDenied},
		{"SlowDown", gcerrors.ResourceExhausted},
		{"InternalError", gcerrors.Unknown},
	}
	b := &bucket{}
	for _, tc := range tests {
		t.Run(tc.code, func(t *testing.T) {
			err := &smithy.GenericAPIError{Code: tc.code}
			if got := b.ErrorCode(err); got != tc.want {
				t.Errorf("ErrorCode(%q) = %v, want %v", tc.code, got, tc.want)
			}
		})
	}
}

func TestToServerSideEncryptionType(t *testing.T) {
	tests := []struct {
		value         string
		sseType       types.ServerSideEncryption
		expectedError error
	}{
		// OK.
		{"AES256", types.ServerSideEncryptionAes256, nil},
		// OK, KMS
		{"aws:kms", types.ServerSideEncryptionAwsKms, nil},
		// OK, KMS
		{"aws:kms:dsse", types.ServerSideEncryptionAwsKmsDsse, nil},
		// OK, AES256 mixed case
		{"Aes256", types.ServerSideEncryptionAes256, nil},
		// Invalid SSE type
		{"invalid", "", fmt.Errorf("'invalid' is not a valid value for %q", sseTypeParamKey)},
	}

	for _, test := range tests {
		sseType, err := toServerSideEncryptionType(test.value)
		if ((err != nil) != (test.expectedError != nil)) && err.Error() != test.expectedError.Error() {
			t.Errorf("%s: got error \"%v\", want error \"%v\"", test.value, err, test.expectedError)
		}
		if sseType != test.sseType {
			t.Errorf("%s: got type %v, want type %v", test.value, sseType, test.sseType)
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
		w.Header().Set("Content-Range", "bytes 0-0/10")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "x")
	}))
	defer srv.Close()

	rt := &closeCountingTransport{base: http.DefaultTransport}
	client := s3.New(s3.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(srv.URL),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider("key", "secret", ""),
		HTTPClient:   &http.Client{Transport: rt},
	})
	ctx := context.Background()
	b, err := OpenBucket(ctx, client, "mybucket", nil)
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

func TestURLOpenerDoesNotChangeOptions(t *testing.T) {
	ctx := context.Background()
	opener := &URLOpener{Options: Options{UseLegacyList: true}}
	want := opener.Options
	for _, s := range []string{
		"s3://mybucket?region=us-west-1&ssetype=aws:kms&kmskeyid=key1",
		"s3://mybucket?region=us-west-1&request_checksum_calculation=when_required",
	} {
		u, err := url.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		bucket, err := opener.OpenBucketURL(ctx, u)
		if err != nil {
			t.Fatal(err)
		}
		if err := bucket.Close(); err != nil {
			t.Error(err)
		}
		if opener.Options != want {
			t.Errorf("%s: opener.Options changed to %+v, want %+v", s, opener.Options, want)
		}
	}
}

func TestConfigureHTTPTransport(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	for _, test := range []struct {
		name   string
		scheme string
		opener blob.BucketURLOpener
	}{
		{"default opener", Scheme, new(urlSessionOpener)},
		// A URLOpener on a custom mux, under another scheme.
		{"URLOpener", "minio", &URLOpener{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			requests.Store(0)
			var configured atomic.Int32
			var gotScheme string
			var gotMaxIdle int
			mux := new(blob.URLMux)
			mux.RegisterBucket(test.scheme, test.opener)
			mux.SetOptions(&blob.URLOpenerOptions{
				ConfigureHTTPTransport: func(scheme string, tr *http.Transport) {
					configured.Add(1)
					gotScheme = scheme
					// Starts from the AWS SDK defaults.
					gotMaxIdle = tr.MaxIdleConnsPerHost
					tr.MaxIdleConnsPerHost = 64
				},
			})
			ctx := context.Background()
			b, err := mux.OpenBucket(ctx, test.scheme+"://mybucket?region=us-east-1&anonymous=true&use_path_style=true&endpoint="+url.QueryEscape(srv.URL))
			if err != nil {
				t.Fatal(err)
			}
			defer closeWithErrorCheck(t, b)

			if _, err := b.Exists(ctx, "key"); err != nil {
				t.Fatalf("Exists: %v", err)
			}
			if got := configured.Load(); got != 1 {
				t.Errorf("ConfigureHTTPTransport called %d times, want 1", got)
			}
			if gotScheme != test.scheme {
				t.Errorf("ConfigureHTTPTransport got scheme %q, want %q", gotScheme, test.scheme)
			}
			if want := awshttp.DefaultHTTPTransportMaxIdleConnsPerHost; gotMaxIdle != want {
				t.Errorf("transport passed to ConfigureHTTPTransport had MaxIdleConnsPerHost %d, want SDK default %d", gotMaxIdle, want)
			}
			if requests.Load() == 0 {
				t.Error("no request reached the test server")
			}

			var client *s3.Client
			if !b.As(&client) {
				t.Fatal("As(*s3.Client) failed")
			}
			bc, ok := client.Options().HTTPClient.(*awshttp.BuildableClient)
			if !ok {
				t.Fatalf("HTTPClient is %T, want *awshttp.BuildableClient", client.Options().HTTPClient)
			}
			if got := bc.GetTransport().MaxIdleConnsPerHost; got != 64 {
				t.Errorf("MaxIdleConnsPerHost = %d, want 64", got)
			}
		})
	}
}

func TestConfigureHTTPClientKeepsBase(t *testing.T) {
	base := awshttp.NewBuildableClient().WithTransportOptions(func(tr *http.Transport) {
		tr.IdleConnTimeout = 42 * time.Second
	})
	got := configureHTTPClient(base, func(tr *http.Transport) {
		tr.MaxConnsPerHost = 7
	})
	tr := got.(*awshttp.BuildableClient).GetTransport()
	if tr.MaxConnsPerHost != 7 {
		t.Errorf("MaxConnsPerHost = %d, want 7", tr.MaxConnsPerHost)
	}
	if tr.IdleConnTimeout != 42*time.Second {
		t.Errorf("IdleConnTimeout = %v, want the base client's 42s", tr.IdleConnTimeout)
	}
	if base.GetTransport().MaxConnsPerHost == 7 {
		t.Error("base client was modified")
	}
}
