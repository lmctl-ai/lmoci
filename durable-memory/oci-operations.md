# OCI operations

Use the Go executable. The active release and shared lmcloud host already use Go and the Oracle SDK signing dependency. Registering SDK clients there reuses the native release and lmcode Go runtime. The Java implementation is a separate typed host with its own cred store and GraalVM reflection configuration. The new schema is separate from lmcloud because existing lmcode inputs bind to the exact shared schema bytes.

## Calls and credentials

The `oci` command uses the OCI Go SDK's configuration provider with `~/.oci/config` and the `DEFAULT` profile. Set `OCI_CONFIG_FILE` or `OCI_CLI_PROFILE` for another file or profile. Use an API signing key configured for that profile. Debug logging must be unset. The operation failure envelope carries sanitized codes and a request ID when available.

```bash
lmoci oci --lmcode-schema --json
lmoci oci describe compute LaunchInstance
lmoci oci --live call identity ListRegions '{}'
lmoci oci --live call compute ListInstances '{"CompartmentId":"<compartment>"}' '{"all_pages":true}'
```

In lmscript, load the schema served by `lmoci oci --lmcode-schema --json`. In an `_lmcode_` block, call `oci.call(service, operation, params, options)` with JSON strings for params and options. Return the resulting string through the lmcode result sink and parse it in lmscript. Use `[lmoci, "oci", "--live", "--lmcode", "$DSLFILE"]` as the host command.

Use service names `compute`, `network`, `identity`, `limits`, `budgets`, `usage`, `scheduler`, `monitoring`, and `notifications`. The operation is the SDK method name. Use SDK request fields as keys and put an SDK body model under its named request field. For example, launch parameters have a `LaunchInstanceDetails` property containing the OCI JSON body, including discriminator fields such as `sourceType`. The call returns `ok`, `data`, and optionally `error`, `next_page` or `work_request_id`. OCI collection responses keep their normal `items` property. Monitoring metric queries are read-only. Metric ingestion uses the matching telemetry-ingestion host in the SDK-selected region. Notifications combines the topic and subscription clients. The generic surface handles JSON operations, with binary streaming and unregistered services outside its current scope.

Use `all_pages: true` on supported list operations to collect all pages, or pass the returned `next_page` as `Page` to fetch one page at a time. The optional `wait` object specifies a read-only operation in the same service, its request `params`, a response `field`, a target string `state`, and `timeout_seconds`. A top-level waiter parameter such as `{"InstanceId":"$result.id"}` reads the ID returned by the initial call. Use `"$work_request_id"` to pass the initial call's work request ID.

## Mutations

Live mutations require both `--live` and `--allow-mutations`. CLI `--dry-run`, call option `dry_run: true`, and lmcode invocation dry mode validate the call without building a client. Mutating operations that support `opc-retry-token` require a caller-supplied `retry_token` option. Persist one token per intended action and reuse it for retries of that same action. OCI tokens generally expire within 24 hours. Reconcile ambiguous outcomes before issuing an action with a new token. Operations without a token have no automatic mutation retry. An out-of-host-capacity response returns `out_of_host_capacity`; tokenized requests back off and retry up to `capacity_retries` times (default 2, maximum 5).

The top-level shared cloud host continues to provide offline and loopback modes. Keep verification fixtures offline or on loopback. A read-only live smoke can use `identity ListRegions` once the operator authorizes use of their configured profile.

- [OCI SDK configuration file](https://docs.oracle.com/en-us/iaas/Content/API/Concepts/sdkconfig.htm)
- [OCI Compute SDK methods and retry-token semantics](https://docs.oracle.com/en-us/iaas/tools/go/latest/core/index.html)

The default read policy uses GET and HEAD verbs extracted from the pinned SDK's generated requests. Regenerate the verb table with `go generate ./internal/operations` when updating the SDK. Explicit policy entries protect notification callbacks and allow known read-only POST queries. Unrecognized verbs require mutation opt-in.
