// SPDX-License-Identifier: MIT

package operations

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/core"
	"github.com/oracle/oci-go-sdk/v65/objectstorage"
)

func loopback(t *testing.T, handler http.HandlerFunc) executor {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return executor{getenv: func(string) string { return "" }, connect: func(service string, _ common.ConfigurationProvider) (any, error) {
		provider := common.NewRawConfigurationProvider("test-tenancy", "test-user", "us-chicago-1", "test-fingerprint", string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})), nil)
		switch service {
		case "compute":
			c, err := core.NewComputeClientWithConfigurationProvider(provider)
			c.Host = server.URL
			return &c, err
		case "objectstorage":
			c, err := objectstorage.NewObjectStorageClientWithConfigurationProvider(provider)
			c.Host = server.URL
			return &c, err
		}
		return nil, fmt.Errorf("unexpected service")
	}}
}

func TestComputeImageOperationsLoopback(t *testing.T) {
	var calls []string
	e := loopback(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		call := r.Method + " " + r.URL.Path
		calls = append(calls, call)
		switch call {
		case "POST /20160918/images":
			var d struct {
				LaunchMode         string            `json:"launchMode"`
				ImageSourceDetails map[string]string `json:"imageSourceDetails"`
			}
			err := json.NewDecoder(r.Body).Decode(&d)
			if err != nil || d.LaunchMode != "PARAVIRTUALIZED" ||
				d.ImageSourceDetails["sourceType"] != "objectStorageTuple" || d.ImageSourceDetails["sourceImageType"] != "QCOW2" ||
				d.ImageSourceDetails["namespaceName"] != "fixture-ns" || d.ImageSourceDetails["bucketName"] != "fixture-bucket" ||
				d.ImageSourceDetails["objectName"] != "fixture.qcow2" || r.Header.Get("opc-retry-token") != "image-token" {
				t.Error("invalid nested image request")
			}
			fmt.Fprint(w, `{"id":"fixture","lifecycleState":"IMPORTING"}`)
		case "GET /20160918/images/fixture":
			fmt.Fprint(w, `{"id":"fixture","lifecycleState":"AVAILABLE","launchMode":"PARAVIRTUALIZED","launchOptions":{"firmware":"UEFI_64"}}`)
		case "PUT /20160918/images/fixture/shapes/VM.Standard.E4.Flex":
			var d core.AddImageShapeCompatibilityEntryDetails
			if json.NewDecoder(r.Body).Decode(&d) != nil || d.MemoryConstraints == nil || d.MemoryConstraints.MinInGBs == nil ||
				*d.MemoryConstraints.MinInGBs != 8 || d.OcpuConstraints == nil || d.OcpuConstraints.Max == nil || *d.OcpuConstraints.Max != 1 {
				t.Error("invalid nested shape compatibility details")
			}
			fmt.Fprint(w, `{"shape":"VM.Standard.E4.Flex","memoryConstraints":{"minInGBs":8},"ocpuConstraints":{"max":1}}`)
		case "GET /20160918/images/fixture/shapes":
			fmt.Fprint(w, `[{"shape":"VM.Standard.E4.Flex","memoryConstraints":{"minInGBs":8},"ocpuConstraints":{"max":1}}]`)
		case "DELETE /20160918/images/fixture":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Error("unexpected compute route", call)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	tests := []struct{ op, params, opts string }{
		{"CreateImage", `{"createImageDetails":{"compartmentId":"fixture-compartment","launchMode":"PARAVIRTUALIZED","imageSourceDetails":{"sourceType":"objectStorageTuple","sourceImageType":"QCOW2","namespaceName":"fixture-ns","bucketName":"fixture-bucket","objectName":"fixture.qcow2"}}}`, `{"retry_token":"image-token"}`},
		{"GetImage", `{"imageId":"fixture"}`, `{}`},
		{"AddImageShapeCompatibilityEntry", `{"imageId":"fixture","shapeName":"VM.Standard.E4.Flex","addImageShapeCompatibilityEntryDetails":{"memoryConstraints":{"minInGBs":8},"ocpuConstraints":{"max":1}}}`, `{}`},
		{"ListImageShapeCompatibilityEntries", `{"imageId":"fixture"}`, `{"all_pages":true}`},
		{"DeleteImage", `{"imageId":"fixture"}`, `{}`},
	}
	for _, test := range tests {
		out := e.execute(context.Background(), true, true, false, "compute", test.op, test.params, test.opts)
		if !out.OK {
			t.Fatalf("%s rejected: %+v", test.op, out.Error)
		}
		if test.op == "GetImage" && out.Data.(map[string]any)["launchOptions"].(map[string]any)["firmware"] != "UEFI_64" {
			t.Fatal("firmware missing")
		}
	}
	if len(calls) != len(tests) {
		t.Fatal(calls)
	}
}

func TestObjectStorageGuards(t *testing.T) {
	e := executor{connect: func(string, common.ConfigurationProvider) (any, error) {
		t.Fatal("must not contact OCI")
		return nil, nil
	}}
	req := `{"namespaceName":"fixture","bucketName":"fixture","objectName":"fixture","filePath":"/missing","sha256":"` + fmt.Sprintf("%064x", 1) + `"}`
	for _, tc := range []struct {
		op, params, code string
		live, allow, dry bool
	}{
		{"UploadFile", req, "", false, false, true},
		{"UploadFile", req, "live_required", false, true, false},
		{"UploadFile", req, "mutation_opt_in_required", true, false, false},
		{"CreateBucket", `{"namespaceName":"fixture","createBucketDetails":{"name":"fixture","compartmentId":"fixture","publicAccessType":"ObjectRead"}}`, "private_bucket_required", true, true, false},
		{"UpdateBucket", `{}`, "unknown_operation", true, true, false},
		{"CreatePreauthenticatedRequest", `{}`, "unknown_operation", true, true, false},
	} {
		out := e.execute(context.Background(), tc.live, tc.allow, tc.dry, "objectstorage", tc.op, tc.params, `{}`)
		if tc.code == "" {
			if !out.OK || !out.DryRun {
				t.Fatal(out)
			}
		} else if out.Error == nil || out.Error.Code != tc.code {
			t.Fatalf("%s: %+v", tc.code, out.Error)
		}
	}
}

func TestObjectStorageUploadLoopback(t *testing.T) {
	old := partRetryDelay
	partRetryDelay = time.Millisecond
	defer func() { partRetryDelay = old }()
	for _, tc := range []struct {
		name         string
		bad          bool
		failStatus   int // 0: the connection ends without an answer
		fails, parts int
	}{
		{"good", false, 0, 0, 1}, {"wrong checksum", true, 0, 0, 1}, {"two lost answers", false, 0, 2, 3},
		{"busy, then good", false, 503, 3, 4}, {"busy for good", true, 503, 9, 4}, {"refused", true, 403, 9, 1},
	} {
		bad := tc.bad
		t.Run(tc.name, func(t *testing.T) {
			content := []byte("fixture image bytes")
			file := filepath.Join(t.TempDir(), "image.qcow2")
			if err := os.WriteFile(file, content, 0600); err != nil {
				t.Fatal(err)
			}
			actual := sha256.Sum256(content)
			composite := sha256.Sum256(actual[:])
			digest := base64.StdEncoding.EncodeToString(composite[:]) + "-1"
			started, parts, commits, aborted := 0, 0, 0, 0
			e := loopback(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method + " " + r.URL.Path {
				case "GET /n/fixture/b/bucket":
					fmt.Fprint(w, `{"name":"bucket","publicAccessType":"NoPublicAccess"}`)
				case "GET /n/fixture/b/bucket/u":
					fmt.Fprint(w, `[{"object":"unrelated","uploadId":"another-upload"}]`)
				case "POST /n/fixture/b/bucket/u":
					started++
					var d objectstorage.CreateMultipartUploadDetails
					if json.NewDecoder(r.Body).Decode(&d) != nil || d.Metadata["opc-meta-multipart-sha256"] != digest ||
						len(d.Metadata) != 3 || d.Metadata["opc-meta-ocivm-owner"] != "fixture" || r.Header.Get("if-none-match") != "*" {
						t.Error("wrong multipart creation")
					}
					fmt.Fprint(w, `{"uploadId":"fixture-upload"}`)
				case "PUT /n/fixture/b/bucket/u/image":
					parts++
					sum := sha256.New()
					n, err := io.Copy(sum, r.Body)
					want := base64.StdEncoding.EncodeToString(actual[:])
					if err != nil || n != int64(len(content)) || base64.StdEncoding.EncodeToString(sum.Sum(nil)) != want ||
						r.Header.Get("opc-content-sha256") != want || r.URL.Query().Get("uploadId") != "fixture-upload" {
						t.Error("wrong streamed body")
					}
					if parts <= tc.fails {
						if tc.failStatus == 0 {
							panic(http.ErrAbortHandler)
						}
						w.WriteHeader(tc.failStatus)
						fmt.Fprint(w, `{"code":"Fixture","message":"fixture"}`)
						return
					}
					if bad {
						want = "bad"
					}
					w.Header().Set("opc-content-sha256", want)
					w.Header().Set("etag", "part-tag")
				case "POST /n/fixture/b/bucket/u/image":
					commits++
					var d objectstorage.CommitMultipartUploadDetails
					if json.NewDecoder(r.Body).Decode(&d) != nil || len(d.PartsToCommit) != 1 || *d.PartsToCommit[0].Etag != "part-tag" ||
						r.Header.Get("if-none-match") != "*" {
						t.Error("wrong commit")
					}
					w.Header().Set("opc-multipart-sha256", digest)
					w.Header().Set("etag", "object-tag")
				case "DELETE /n/fixture/b/bucket/u/image":
					aborted++
					if r.URL.Query().Get("uploadId") != "fixture-upload" {
						t.Error("wrong abort")
					}
					w.WriteHeader(204)
				case "HEAD /n/fixture/b/bucket/o/image":
					w.Header().Set("Content-Length", strconv.Itoa(len(content)))
					w.Header().Set("opc-multipart-sha256", digest)
					w.Header().Set("opc-meta-ocivm-owner", "fixture")
					w.Header().Set("etag", "object-tag")
				default:
					t.Error("unexpected storage route", r.Method, r.URL.Path)
					w.WriteHeader(404)
				}
			})
			p, _ := json.Marshal(map[string]any{"namespaceName": "fixture", "bucketName": "bucket", "objectName": "image", "filePath": file,
				"sha256": hex.EncodeToString(actual[:]), "metadata": map[string]string{"ocivm-owner": "fixture"}})
			got := e.execute(context.Background(), true, true, false, "objectstorage", "UploadFile", string(p), `{}`)
			if started != 1 || parts != tc.parts || got.OK == bad {
				t.Fatalf("multipart outcome: %+v, error=%+v", got, got.Error)
			}
			if bad {
				if (tc.fails == 0 && got.Error.Code != "upload_part_checksum_mismatch") || aborted != 1 || commits != 0 {
					t.Fatal("failed upload not aborted")
				}
			} else {
				if aborted != 0 || commits != 1 {
					t.Fatal("verified upload not committed")
				}
				h := e.execute(context.Background(), true, false, false, "objectstorage", "HeadObject", `{"namespaceName":"fixture","bucketName":"bucket","objectName":"image"}`, `{}`)
				if !h.OK {
					t.Fatalf("head: %+v", h.Error)
				}
				d := h.Data.(map[string]any)
				if d["metadata"].(map[string]string)["ocivm-owner"] != "fixture" || *d["multipartSha256"].(*string) != digest {
					t.Fatal("missing HEAD metadata")
				}
			}
		})
	}
}

func TestObjectStorageCatalogLoopback(t *testing.T) {
	var created, listed, deleted int
	e := loopback(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /n":
			fmt.Fprint(w, `"fixture"`)
		case "POST /n/fixture/b":
			var d objectstorage.CreateBucketDetails
			if json.NewDecoder(r.Body).Decode(&d) != nil || d.PublicAccessType != objectstorage.CreateBucketDetailsPublicAccessTypeNopublicaccess {
				t.Error("create did not enforce private bucket")
			}
			created++
			fmt.Fprint(w, `{"name":"bucket","publicAccessType":"NoPublicAccess"}`)
		case "GET /n/fixture/b":
			fmt.Fprint(w, `[{"name":"bucket"}]`)
		case "GET /n/fixture/b/bucket/o":
			start := r.URL.Query().Get("start")
			listed++
			if start == "" {
				fmt.Fprint(w, `{"objects":[{"name":"alpha"}],"nextStartWith":"beta"}`)
			} else if start == "beta" {
				fmt.Fprint(w, `{"objects":[{"name":"beta"}]}`)
			} else {
				t.Error("unexpected object-list cursor")
				w.WriteHeader(400)
			}
		case "DELETE /n/fixture/b/bucket/o/alpha", "DELETE /n/fixture/b/bucket":
			deleted++
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Error("unexpected storage route", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	})
	for _, tc := range []struct {
		op, params, opts string
		readOnly         bool
	}{
		{"GetNamespace", `{}`, `{}`, true},
		{"CreateBucket", `{"namespaceName":"fixture","createBucketDetails":{"name":"bucket","compartmentId":"fixture"}}`, `{}`, false},
		{"ListBuckets", `{"namespaceName":"fixture","compartmentId":"fixture"}`, `{"all_pages":true}`, true},
		{"ListObjects", `{"namespaceName":"fixture","bucketName":"bucket"}`, `{"all_pages":true}`, true},
		{"DeleteObject", `{"namespaceName":"fixture","bucketName":"bucket","objectName":"alpha"}`, `{}`, false},
		{"DeleteBucket", `{"namespaceName":"fixture","bucketName":"bucket"}`, `{}`, false},
	} {
		r := e.execute(context.Background(), true, !tc.readOnly, false, "objectstorage", tc.op, tc.params, tc.opts)
		if !r.OK {
			t.Fatalf("%s: %+v", tc.op, r.Error)
		}
		if tc.op == "GetNamespace" && r.Data != "fixture" {
			t.Fatal(r.Data)
		}
		if tc.op == "ListObjects" && len(r.Data.([]any)) != 2 {
			t.Fatal(r.Data)
		}
	}
	if created != 1 || listed != 2 || deleted != 2 {
		t.Fatal("incomplete coverage")
	}
}

func TestObjectStorageRerunRefusesExistingUnfinishedUpload(t *testing.T) {
	data := []byte("fixture image bytes")
	file := filepath.Join(t.TempDir(), "image.qcow2")
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	lookups := 0
	e := loopback(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /n/fixture/b/bucket":
			fmt.Fprint(w, `{"name":"bucket","publicAccessType":"NoPublicAccess"}`)
		case "GET /n/fixture/b/bucket/u":
			lookups++
			if r.URL.Query().Get("page") == "" {
				w.Header().Set("opc-next-page", "next")
				fmt.Fprint(w, `[{"object":"image-other","uploadId":"unrelated"}]`)
			} else {
				fmt.Fprint(w, `[{"object":"image","uploadId":"original"}]`)
			}
		default:
			t.Error("rerun must neither mutate nor abort a possibly foreign upload")
			w.WriteHeader(500)
		}
	})
	p, _ := json.Marshal(map[string]any{"namespaceName": "fixture", "bucketName": "bucket", "objectName": "image", "filePath": file, "sha256": hex.EncodeToString(digest[:])})
	got := e.execute(context.Background(), true, true, false, "objectstorage", "UploadFile", string(p), `{}`)
	if got.Error == nil || got.Error.Code != "multipart_upload_pending" || lookups != 2 ||
		*got.Data.(map[string]any)["uploadId"].(*string) != "original" {
		t.Fatalf("pending upload not detected: %+v, error=%+v", got, got.Error)
	}
}
