// SPDX-License-Identifier: MIT

// Package operations exposes JSON-shaped calls to the official OCI Go SDK.
package operations

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/oracle/oci-go-sdk/v65/common"
)

type settings struct {
	DryRun          bool   `json:"dry_run"`
	AllPages        bool   `json:"all_pages"`
	RetryToken      string `json:"retry_token"`
	CapacityRetries int    `json:"capacity_retries"`
	Wait            *wait  `json:"wait"`
}

type wait struct {
	Operation string          `json:"operation"`
	Params    json.RawMessage `json:"params"`
	Field     string          `json:"field"`
	State     string          `json:"state"`
	Timeout   int             `json:"timeout_seconds"`
}

type failure struct {
	Code         string `json:"code"`
	Status       int    `json:"status,omitempty"`
	ProviderCode string `json:"provider_code,omitempty"`
	RequestID    string `json:"request_id,omitempty"`
}

type result struct {
	OK       bool     `json:"ok"`
	Data     any      `json:"data"`
	Error    *failure `json:"error,omitempty"`
	DryRun   bool     `json:"dry_run,omitempty"`
	NextPage string   `json:"next_page,omitempty"`
	WorkID   string   `json:"work_request_id,omitempty"`
}

func reject(code string) result { return result{Error: &failure{Code: code}} }

type executor struct {
	getenv  func(string) string
	connect func(service string, provider common.ConfigurationProvider) (any, error)
	pause   func(context.Context, time.Duration) error
}

// Execute returns a JSON result. SDK error texts and credential details never
// enter the result, and planning never needs a credential or a client.
func Execute(ctx context.Context, getenv func(string) string, live, allowMutations, dry bool, service, operation, params, options string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	e := executor{getenv: getenv, connect: newClient}
	result := e.execute(ctx, live, allowMutations, dry, service, operation, params, options)
	data, err := json.Marshal(result)
	if err != nil {
		return `{"ok":false,"data":null,"error":{"code":"unsupported_response"}}`
	}
	return string(data)
}

var identifierPattern = regexp.MustCompile(`^[A-Za-z0-9._:/-]{1,255}$`)
var retryTokenPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

func (e executor) execute(ctx context.Context, live, allowMutations, dry bool, service, operation, params, options string) result {
	service = strings.ToLower(strings.TrimSpace(service))
	opts := settings{CapacityRetries: 2}
	if len(params) > 2<<20 || len(options) > 2<<20 || !decodeOptions(options, &opts) ||
		opts.CapacityRetries < 0 || opts.CapacityRetries > 5 || (opts.Wait != nil && opts.AllPages) {
		return reject("invalid_options")
	}
	op, ok := lookupOperation(service, operation)
	if !ok {
		return reject("unknown_operation")
	}
	request, err := bind(op.request, params)
	if err != nil {
		return reject("invalid_params")
	}
	if service == "objectstorage" {
		if code := validateStorageRequest(operation, request); code != "" {
			return reject(code)
		}
	}
	token := request.FieldByName("OpcRetryToken")
	if opts.RetryToken != "" && (!token.IsValid() || !retryTokenPattern.MatchString(opts.RetryToken)) {
		return reject("invalid_retry_token")
	}
	if opts.AllPages && (!op.readOnly || !pageField(operation, request).IsValid()) {
		return reject("pagination_unsupported")
	}
	var waiter *invocation
	if opts.Wait != nil {
		w, ok := lookupOperation(service, opts.Wait.Operation)
		if !ok || !w.readOnly || opts.Wait.Field == "" || opts.Wait.State == "" || opts.Wait.Timeout < 1 || opts.Wait.Timeout > 3600 {
			return reject("invalid_waiter")
		}
		wreq, err := bind(w.request, string(opts.Wait.Params))
		if err != nil {
			return reject("invalid_waiter")
		}
		waiter = &invocation{operation: opts.Wait.Operation, request: wreq, readOnly: true}
	}
	if dry || opts.DryRun {
		return result{OK: true, DryRun: true}
	}
	if !live {
		return reject("live_required")
	}
	if !op.readOnly && !allowMutations {
		return reject("mutation_opt_in_required")
	}
	if !op.readOnly && token.IsValid() && opts.RetryToken == "" {
		return reject("retry_token_required")
	}
	if opts.RetryToken != "" {
		token.Set(reflect.ValueOf(&opts.RetryToken))
	}
	// The SDK can log raw HTTP data when debugging is enabled.
	if _, set := os.LookupEnv("OCI_GO_SDK_DEBUG"); set {
		return reject("sdk_debug_must_be_unset")
	}
	provider, err := profile(e.getenv)
	if err != nil {
		return reject("oci_config_invalid")
	}
	client, err := e.connect(service, provider)
	if err != nil {
		return reject("oci_client_unavailable")
	}
	if service == "objectstorage" && operation == "UploadFile" {
		return uploadFile(ctx, client, request.Interface().(uploadFileRequest))
	}
	// Bound each network attempt independently so a slow OCI endpoint cannot
	// consume the whole retry budget. The outer deadline covers the complete
	// operation, including bounded 401 and transport retries.
	requestContext, cancel := context.WithTimeout(ctx, 2*time.Minute)
	call := invocation{operation: operation, request: request, readOnly: op.readOnly, pause: e.pause}
	out := call.run(requestContext, client, opts)
	cancel()
	if !out.OK || waiter == nil {
		return out
	}
	waited := reject("wait_reference_missing")
	if resolveWaitParams(waiter.request, out) {
		waited = waitFor(ctx, client, *waiter, *opts.Wait, out)
	}
	if !waited.OK {
		waited.Data, waited.WorkID = out.Data, out.WorkID
	}
	return waited
}

func profile(getenv func(string) string) (common.ConfigurationProvider, error) {
	path := strings.TrimSpace(getenv("OCI_CONFIG_FILE"))
	if path == "" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, "~\\") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		if path == "" {
			path = filepath.Join(home, ".oci", "config")
		} else {
			path = filepath.Join(home, path[2:])
		}
	}
	name := strings.TrimSpace(getenv("OCI_CLI_PROFILE"))
	if name == "" {
		name = "DEFAULT"
	}
	return common.ConfigurationProviderFromFileWithProfile(path, name, "")
}

type invocation struct {
	operation string
	request   reflect.Value
	readOnly  bool
	pause     func(context.Context, time.Duration) error
	retries   int
}

func (i *invocation) run(ctx context.Context, client any, opts settings) result {
	client, ok := operationClient(client, i.operation)
	if !ok {
		return reject("oci_client_unavailable")
	}
	method := reflect.ValueOf(client).MethodByName(i.operation)
	if m := i.request.FieldByName("RequestMetadata"); m.IsValid() {
		policy := common.NoRetryPolicy()
		m.Set(reflect.ValueOf(common.RequestMetadata{RetryPolicy: &policy}))
	}
	var first result
	var pages []any
	seen := make(map[string]bool)
	for page := 0; page < 1000; page++ {
		response, err := i.send(ctx, method, opts)
		if err != nil {
			return classifyError(ctx, err, i.retries > 0)
		}
		out := unpack(response)
		if !out.OK || !opts.AllPages {
			return out
		}
		if page == 0 {
			first = out
		}
		items, ok := pageItems(out.Data)
		if !ok {
			return reject("pagination_unsupported")
		}
		pages = append(pages, items...)
		if out.NextPage == "" {
			first.NextPage = ""
			if collection, ok := first.Data.(map[string]any); ok {
				collection["items"] = nonNil(pages)
			} else {
				first.Data = nonNil(pages)
			}
			return first
		}
		if seen[out.NextPage] {
			return reject("pagination_invalid_cursor")
		}
		seen[out.NextPage] = true
		cursor := pageField(i.operation, i.request)
		if cursor.Kind() != reflect.Pointer || cursor.Type().Elem().Kind() != reflect.String ||
			(!cursor.IsNil() && cursor.Elem().String() == out.NextPage) {
			return reject("pagination_invalid_cursor")
		}
		cursor.Set(reflect.ValueOf(&out.NextPage))
	}
	return reject("pagination_limit")
}

func pageField(operation string, request reflect.Value) reflect.Value {
	if operation == "ListObjects" {
		return request.FieldByName("Start")
	}
	return request.FieldByName("Page")
}

func nonNil(items []any) []any {
	if items == nil {
		return []any{}
	}
	return items
}

func pageItems(data any) ([]any, bool) {
	if collection, ok := data.(map[string]any); ok {
		data = collection["items"]
	}
	if data == nil {
		return nil, true
	}
	items, ok := data.([]any)
	return items, ok
}

func (i *invocation) send(ctx context.Context, method reflect.Value, opts settings) (reflect.Value, error) {
	args := []reflect.Value{reflect.ValueOf(ctx)}
	if method.Type().NumIn() == 2 {
		args = append(args, i.request)
	}
	wait := i.pause
	if wait == nil {
		wait = pause
	}
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			i.retries++
		}
		attemptCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		callArgs := append([]reflect.Value{reflect.ValueOf(attemptCtx)}, args[1:]...)
		values := method.Call(callArgs)
		cancel()
		if values[1].IsNil() {
			return values[0], nil
		}
		err := values[1].Interface().(error)
		isCapacity := capacity(err)
		var service common.ServiceError
		isServiceError := errors.As(err, &service)
		unauthorized := isServiceError && service.GetHTTPStatusCode() == 401
		retry := isCapacity && attempt < opts.CapacityRetries && opts.RetryToken != ""
		if !isCapacity && attempt < 5 && (i.readOnly || opts.RetryToken != "") {
			var transport net.Error
			retry = isServiceError && (unauthorized || service.GetHTTPStatusCode() == 429 || service.GetHTTPStatusCode() >= 500)
			retry = retry || (ctx.Err() == nil && (errors.As(err, &transport) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)))
		}
		if !retry {
			return reflect.Value{}, err
		}
		backoff := time.Second << attempt
		if unauthorized {
			// Allow time for a newly registered IAM key to propagate.
			backoff = [...]time.Duration{1, 3, 10, 30, 60}[attempt] * time.Second
		}
		if pauseErr := wait(ctx, backoff); pauseErr != nil {
			if unauthorized {
				return reflect.Value{}, err
			}
			return reflect.Value{}, pauseErr
		}
	}
}

func capacity(err error) bool {
	var service common.ServiceError
	if !errors.As(err, &service) {
		return false
	}
	code := strings.ToLower(service.GetCode())
	message := strings.ToLower(service.GetMessage())
	return code == "outofhostcapacity" || strings.Contains(message, "out of host capacity")
}

func classifyError(ctx context.Context, err error, retried bool) result {
	var service common.ServiceError
	// A 401 can arrive on the final retry at the same moment the outer
	// deadline expires. Preserve the authentication diagnosis and OCI status
	// instead of collapsing it into a generic timeout.
	if errors.As(err, &service) && service.GetHTTPStatusCode() == 401 {
		out := reject("authentication_failed")
		if retried {
			out.Error.Code = "authentication_failed_after_retries"
		}
		out.Error.Status = service.GetHTTPStatusCode()
		if identifierPattern.MatchString(service.GetCode()) {
			out.Error.ProviderCode = service.GetCode()
		}
		if identifierPattern.MatchString(service.GetOpcRequestID()) {
			out.Error.RequestID = service.GetOpcRequestID()
		}
		return out
	}
	if ctx.Err() == context.DeadlineExceeded {
		return reject("request_timeout")
	}
	if ctx.Err() != nil && !(errors.As(err, &service) && service.GetHTTPStatusCode() == 401) {
		return reject("request_interrupted")
	}
	out := reject("oci_request_failed")
	if errors.Is(err, context.DeadlineExceeded) {
		out.Error.Code = "request_timeout"
	}
	var transport net.Error
	if errors.As(err, &transport) && transport.Timeout() {
		out.Error.Code = "request_timeout"
	}
	if errors.As(err, &service) {
		out.Error.Status = service.GetHTTPStatusCode()
		if service.GetHTTPStatusCode() == 401 {
			if retried {
				out.Error.Code = "authentication_failed_after_retries"
			} else {
				out.Error.Code = "authentication_failed"
			}
		}
		if identifierPattern.MatchString(service.GetCode()) {
			out.Error.ProviderCode = service.GetCode()
		}
		if identifierPattern.MatchString(service.GetOpcRequestID()) {
			out.Error.RequestID = service.GetOpcRequestID()
		}
		if capacity(err) {
			out.Error.Code = "out_of_host_capacity"
		}
	}
	return out
}

func pause(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// A waiter can get the resource just created without needing a second call from
// the script. References are limited to top-level string outputs and inputs.
func resolveWaitParams(request reflect.Value, out result) bool {
	object, _ := out.Data.(map[string]any)
	for i := 0; i < request.NumField(); i++ {
		field := request.Field(i)
		if field.Kind() != reflect.Pointer || field.IsNil() || field.Elem().Kind() != reflect.String {
			continue
		}
		if field.Elem().String() == "$work_request_id" {
			if out.WorkID == "" {
				return false
			}
			field.Elem().SetString(out.WorkID)
		} else if key, ref := strings.CutPrefix(field.Elem().String(), "$result."); ref {
			value, ok := object[key].(string)
			if !ok || value == "" {
				return false
			}
			field.Elem().SetString(value)
		}
	}
	return true
}

func waitFor(ctx context.Context, client any, call invocation, w wait, initial result) result {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(w.Timeout)*time.Second)
	defer cancel()
	for {
		out := call.run(ctx, client, settings{})
		if ctx.Err() != nil {
			return reject("wait_timeout")
		}
		if !out.OK {
			return out
		}
		if object, ok := out.Data.(map[string]any); ok && object[w.Field] == w.State {
			out.WorkID = initial.WorkID
			return out
		}
		if err := pause(ctx, 2*time.Second); err != nil {
			return reject("wait_timeout")
		}
	}
}
