// SPDX-License-Identifier: MIT

package operations

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/core"
	"github.com/oracle/oci-go-sdk/v65/monitoring"
)

type scriptedCompute struct {
	pages  []string
	tokens []string
}

func (c *scriptedCompute) ListInstances(_ context.Context, request core.ListInstancesRequest) (core.ListInstancesResponse, error) {
	if request.CompartmentId == nil || *request.CompartmentId != "test-compartment" {
		return core.ListInstancesResponse{}, fmt.Errorf("missing compartment")
	}
	page := ""
	if request.Page != nil {
		page = *request.Page
	}
	c.pages = append(c.pages, page)
	response := core.ListInstancesResponse{Items: []core.Instance{{Id: common.String("fixture-" + page)}}}
	if page == "" {
		response.OpcNextPage = common.String("second")
	}
	return response, nil
}

func (c *scriptedCompute) LaunchInstance(_ context.Context, request core.LaunchInstanceRequest) (core.LaunchInstanceResponse, error) {
	c.tokens = append(c.tokens, *request.OpcRetryToken)
	if _, ok := request.SourceDetails.(core.InstanceSourceViaImageDetails); !ok {
		return core.LaunchInstanceResponse{}, fmt.Errorf("missing typed image source")
	}
	if len(c.tokens) == 1 {
		return core.LaunchInstanceResponse{}, mockCapacity{}
	}
	return core.LaunchInstanceResponse{Instance: core.Instance{Id: common.String("fixture")}}, nil
}

type mockCapacity struct{}

func (mockCapacity) Error() string           { return "this internal detail must never be serialized" }
func (mockCapacity) GetHTTPStatusCode() int  { return 500 }
func (mockCapacity) GetMessage() string      { return "Out of host capacity" }
func (mockCapacity) GetCode() string         { return "InternalError" }
func (mockCapacity) GetOpcRequestID() string { return "fixture-request" }

type mockAuth struct{ attempts int }

func (m *mockAuth) ListInstances(_ context.Context, _ core.ListInstancesRequest) (core.ListInstancesResponse, error) {
	m.attempts++
	if m.attempts < 3 {
		return core.ListInstancesResponse{}, mockServiceError{status: 401, code: "NotAuthenticated"}
	}
	return core.ListInstancesResponse{Items: []core.Instance{{Id: common.String("after-auth-retry")}}}, nil
}

type mockServiceError struct {
	status int
	code   string
}

func (e mockServiceError) Error() string           { return e.code }
func (e mockServiceError) GetHTTPStatusCode() int  { return e.status }
func (e mockServiceError) GetMessage() string      { return "transient auth" }
func (e mockServiceError) GetCode() string         { return e.code }
func (e mockServiceError) GetOpcRequestID() string { return "fixture-auth-retry" }

type mockAuthExhausted struct{ attempts int }

func (m *mockAuthExhausted) ListInstances(_ context.Context, _ core.ListInstancesRequest) (core.ListInstancesResponse, error) {
	m.attempts++
	return core.ListInstancesResponse{}, mockServiceError{status: 401, code: "NotAuthenticated"}
}

const listParams = `{"CompartmentId":"test-compartment"}`
const launchParams = `{"LaunchInstanceDetails":{"availabilityDomain":"fixture-ad","compartmentId":"test-compartment","sourceDetails":{"sourceType":"image","imageId":"fixture-image"}}}`

func TestDryRunAndMutationGate(t *testing.T) {
	e := executor{connect: func(string, common.ConfigurationProvider) (any, error) {
		t.Fatal("plan and rejected calls must never create a client")
		return nil, nil
	}}
	for _, test := range []struct {
		name, params, options, code string
		live, allow, dry            bool
	}{
		{"LaunchInstance", launchParams, "{}", "", false, false, true},
		{"LaunchInstance", launchParams, `{"dry_run":true}`, "", true, true, false},
		{"LaunchInstance", launchParams, "{}", "mutation_opt_in_required", true, false, false},
		{"LaunchInstance", launchParams, "{}", "retry_token_required", true, true, false},
		{"LaunchInstance", `{"OpcRetryToken":"bypass"}`, "{}", "invalid_params", true, true, true},
		{"ListInstances", listParams, "{}", "live_required", false, false, false},
		{"InstanceAction", `{"InstanceId":"fixture","Action":"STOP"}`, "{}", "mutation_opt_in_required", true, false, false},
		{"SetRegion", "{}", "{}", "unknown_operation", true, true, false},
	} {
		got := e.execute(context.Background(), test.live, test.allow, test.dry, "compute", test.name, test.params, test.options)
		if test.code == "" {
			if !got.OK || !got.DryRun {
				t.Fatalf("expected dry run: %+v", got)
			}
		} else if got.Error == nil || got.Error.Code != test.code {
			t.Fatalf("%s expected %s: %+v", test.name, test.code, got)
		}
	}
}

func TestListPagesAndStableCapacityRetry(t *testing.T) {
	client := &scriptedCompute{}
	e := executor{getenv: func(string) string { return "" },
		connect: func(string, common.ConfigurationProvider) (any, error) { return client, nil }}
	run := func(op, params, opts string) result {
		return e.execute(context.Background(), true, true, false, "compute", op, params, opts)
	}
	list := run("ListInstances", listParams, `{"all_pages":true}`)
	if !list.OK || len(client.pages) != 2 || client.pages[1] != "second" || len(list.Data.([]any)) != 2 {
		t.Fatalf("pagination failed: %+v, pages %v", list, client.pages)
	}
	first := run("LaunchInstance", launchParams, `{"retry_token":"stable-test","capacity_retries":0}`)
	if first.Error == nil || first.Error.Code != "out_of_host_capacity" {
		t.Fatalf("capacity classification failed: %+v", first)
	}
	client.tokens = nil
	out := run("LaunchInstance", launchParams, `{"retry_token":"stable-test","capacity_retries":1}`)
	if !out.OK || len(client.tokens) != 2 || client.tokens[0] != "stable-test" || client.tokens[0] != client.tokens[1] {
		t.Fatalf("retry failed: %+v, tokens %v", out, client.tokens)
	}
}

func TestReadRetriesTransient401(t *testing.T) {
	client := &mockAuth{}
	e := executor{getenv: func(string) string { return "" }, connect: func(string, common.ConfigurationProvider) (any, error) { return client, nil }}
	out := e.execute(context.Background(), true, false, false, "compute", "ListInstances", listParams, "{}")
	if !out.OK || client.attempts != 3 {
		t.Fatalf("read did not retry bounded transient 401: attempts=%d result=%+v", client.attempts, out)
	}
}

func TestRead401ExhaustionIsClearAndBounded(t *testing.T) {
	client := &mockAuthExhausted{}
	var total time.Duration
	e := executor{getenv: func(string) string { return "" },
		connect: func(string, common.ConfigurationProvider) (any, error) { return client, nil },
		pause:   func(_ context.Context, delay time.Duration) error { total += delay; return nil }}
	out := e.execute(context.Background(), true, false, false, "compute", "ListInstances", listParams, "{}")
	if out.Error == nil || out.Error.Code != "authentication_failed_after_retries" || client.attempts != 6 || total != 104*time.Second {
		t.Fatalf("expected bounded clear auth failure: attempts=%d delay=%s result=%+v", client.attempts, total, out)
	}
}

func TestNamedProfile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte("[DEFAULT]\nregion=us-ashburn-1\n[FIXTURE]\nregion=us-phoenix-1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"OCI_CONFIG_FILE": path}
	for _, tc := range []struct{ profile, region string }{{"", "us-ashburn-1"}, {"FIXTURE", "us-phoenix-1"}} {
		env["OCI_CLI_PROFILE"] = tc.profile
		provider, err := profile(func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		if region, err := provider.Region(); err != nil || region != tc.region {
			t.Fatalf("profile %q resolved %q: %v", tc.profile, region, err)
		}
	}
}

func TestCatalogEntriesAreSDKOperations(t *testing.T) {
	for service, definition := range Catalog() {
		for operation := range definition.Operations {
			if _, ok := RequestType(service, operation); !ok {
				t.Errorf("%s.%s lacks a matching SDK operation", service, operation)
			}
		}
	}
}

func TestSDKSignsReadOnlyRequestFromProfile(t *testing.T) {
	dir := t.TempDir()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dir, "fixture.pem")
	keyData := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := os.WriteFile(keyPath, keyData, 0600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "config")
	config := "[FIXTURE]\nregion=us-ashburn-1\ntenancy=test-tenancy\nuser=test-user\nfingerprint=test-fingerprint\nkey_file=" + keyPath + "\n"
	if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/20160918/instances" || r.URL.Query().Get("compartmentId") != "test-compartment" ||
			!strings.Contains(r.Header.Get("Authorization"), "test-tenancy/test-user/test-fingerprint") {
			t.Error("unexpected SDK method, request shape or signer")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":"fixture","lifecycleState":"RUNNING"}]`))
	}))
	defer server.Close()

	env := map[string]string{"OCI_CONFIG_FILE": configPath, "OCI_CLI_PROFILE": "FIXTURE"}
	e := executor{
		getenv: func(k string) string { return env[k] },
		connect: func(service string, provider common.ConfigurationProvider) (any, error) {
			client, err := newClient(service, provider)
			if err != nil {
				return nil, err
			}
			compute := client.(*core.ComputeClient)
			compute.Host = server.URL
			return compute, nil
		},
	}
	out := e.execute(context.Background(), true, false, false, "compute", "ListInstances", listParams, "{}")
	if !out.OK || len(out.Data.([]any)) != 1 {
		t.Fatalf("loopback SDK request failed: %+v, error %+v", out, out.Error)
	}
}

func TestMonitoringUsesSeparateIngestionHost(t *testing.T) {
	client := &monitoring.MonitoringClient{}
	client.Host = "https://telemetry.us-chicago-1.oraclecloud.com"
	alternate, ok := operationClient(client, "PostMetricData")
	if !ok || alternate.(*monitoring.MonitoringClient).Host != "https://telemetry-ingestion.us-chicago-1.oraclecloud.com" {
		t.Fatal("metric publish did not select the ingestion endpoint")
	}
	query, ok := operationClient(client, "SummarizeMetricsData")
	if !ok || query != client || client.Host != "https://telemetry.us-chicago-1.oraclecloud.com" {
		t.Fatal("query client endpoint changed")
	}
}

func TestObservabilityPolicy(t *testing.T) {
	e := executor{connect: func(string, common.ConfigurationProvider) (any, error) {
		t.Fatal("dry or rejected operation must not create an SDK client")
		return nil, nil
	}}
	metric := `{"PostMetricDataDetails":{"metricData":[]}}`
	for _, test := range []struct{ service, op, params string }{
		{"monitoring", "PostMetricData", metric},
		{"notifications", "CreateTopic", `{"CreateTopicDetails":{"compartmentId":"fixture","name":"fixture"}}`},
		{"notifications", "CreateSubscription", `{"CreateSubscriptionDetails":{"compartmentId":"fixture","topicId":"fixture","protocol":"SMS","endpoint":"fixture"}}`},
	} {
		blocked := e.execute(context.Background(), true, false, false, test.service, test.op, test.params, "{}")
		if blocked.Error == nil || blocked.Error.Code != "mutation_opt_in_required" {
			t.Fatalf("%s should require mutation opt-in: %+v", test.op, blocked.Error)
		}
		dry := e.execute(context.Background(), true, true, true, test.service, test.op, test.params, "{}")
		if !dry.OK || !dry.DryRun {
			t.Fatalf("%s failed dry validation: %+v", test.op, dry.Error)
		}
	}
	if sample, ok := lookupOperation("monitoring", "SummarizeMetricsData"); !ok || !sample.readOnly {
		t.Fatal("metric queries must be available for read-only calls")
	}
}

type dropClient struct {
	tokens  []string
	deletes int
	bounded bool
}

func (c *dropClient) LaunchInstance(ctx context.Context, r core.LaunchInstanceRequest) (core.LaunchInstanceResponse, error) {
	deadline, exists := ctx.Deadline()
	c.bounded = exists && time.Until(deadline) <= 20*time.Second
	c.tokens = append(c.tokens, *r.OpcRetryToken)
	if len(c.tokens) == 1 {
		return core.LaunchInstanceResponse{}, io.ErrUnexpectedEOF
	}
	return core.LaunchInstanceResponse{}, nil
}

func (c *dropClient) TerminateInstance(_ context.Context, _ core.TerminateInstanceRequest) (core.TerminateInstanceResponse, error) {
	c.deletes++
	return core.TerminateInstanceResponse{}, io.ErrUnexpectedEOF
}

func TestDroppedConnectionOnlyRetriesWithToken(t *testing.T) {
	client := &dropClient{}
	e := executor{getenv: func(string) string { return "" },
		connect: func(string, common.ConfigurationProvider) (any, error) { return client, nil }}
	out := e.execute(context.Background(), true, true, false, "compute", "LaunchInstance", launchParams, `{"retry_token":"same-token"}`)
	if !out.OK || len(client.tokens) != 2 || client.tokens[0] != client.tokens[1] || !client.bounded {
		t.Fatalf("launch did not reuse its token across dropped connection: %+v", out.Error)
	}
	out = e.execute(context.Background(), true, true, false, "compute", "TerminateInstance", `{"InstanceId":"fixture"}`, "{}")
	if out.OK || client.deletes != 1 {
		t.Fatalf("unsafe termination must never retry: attempts %d", client.deletes)
	}
}

func TestBootVolumesIsAReadOnlyList(t *testing.T) {
	spec, ok := lookupOperation("blockstorage", "ListBootVolumes")
	if !ok || !spec.readOnly {
		t.Fatal("boot volumes must be visible to the read-only storage guard")
	}
}

func TestSDKHTTPMethodsAreAuthoritative(t *testing.T) {
	for _, test := range []struct {
		service, operation, verb string
		readOnly                 bool
	}{
		{"compute", "GetVnicAttachment", "GET", true},
		{"compute", "ListImages", "GET", true},
		{"compute", "ListVnicAttachments", "GET", true},
		{"network", "GetVnic", "GET", true},
		{"notifications", "GetUnsubscription", "GET", false},
		{"notifications", "GetConfirmSubscription", "GET", false},
		{"compute", "AttachVnic", "POST", false},
		{"compute", "CreateComputeCapacityReport", "POST", true},
	} {
		desc, ok := Describe(test.service, test.operation)
		spec, found := lookupOperation(test.service, test.operation)
		if !ok || !found || desc.HTTPMethod != test.verb || desc.ReadOnly != test.readOnly || spec.readOnly != test.readOnly {
			t.Errorf("%s.%s policy mismatch: %+v", test.service, test.operation, desc)
		}
	}
}

func TestUnsafe401IsNotReportedAsAfterRetries(t *testing.T) {
	// A mutation is rejected before a client call unless explicitly allowed.
	e := executor{getenv: func(string) string { return "" }, connect: func(string, common.ConfigurationProvider) (any, error) {
		return &unsafe401Client{}, nil
	}}
	out := e.execute(context.Background(), true, true, false, "compute", "TerminateInstance", `{"InstanceId":"fixture"}`, "{}")
	if out.Error == nil || out.Error.Code != "authentication_failed" {
		t.Fatalf("unsafe 401 should be a single authentication failure: %+v", out.Error)
	}
}

type unsafe401Client struct{}

func (unsafe401Client) TerminateInstance(context.Context, core.TerminateInstanceRequest) (core.TerminateInstanceResponse, error) {
	return core.TerminateInstanceResponse{}, mockServiceError{status: 401, code: "NotAuthenticated"}
}

func TestOuterDeadlineIsTimeout(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	out := classifyError(ctx, context.DeadlineExceeded, true)
	if out.Error == nil || out.Error.Code != "request_timeout" {
		t.Fatalf("expired outer deadline should be request_timeout: %+v", out.Error)
	}
}

func TestExpiredOuterDeadlinePreserves401(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	out := classifyError(ctx, mockServiceError{status: 401, code: "NotAuthenticated"}, true)
	if out.Error == nil || out.Error.Code != "authentication_failed_after_retries" || out.Error.Status != 401 || out.Error.ProviderCode != "NotAuthenticated" {
		t.Fatalf("expired auth retry lost OCI diagnosis: %+v", out.Error)
	}
}

func TestLimitsIncreaseReadOnlyCatalog(t *testing.T) {
	for _, operation := range []string{"ListLimitsIncreaseRequests", "GetLimitsIncreaseRequest", "ListLimitsIncreaseItemRequests", "GetLimitsIncreaseItemRequest"} {
		spec, ok := lookupOperation("limitsincrease", operation)
		if !ok || !spec.readOnly {
			t.Fatalf("limitsincrease.%s must be a read-only SDK operation", operation)
		}
	}
	if got, ok := RequestType("limitsincrease", "ListLimitsIncreaseItemRequests"); !ok || got.Name() != "ListLimitsIncreaseItemRequestsRequest" {
		t.Fatalf("unexpected item request type: %v %v", got, ok)
	}
}
