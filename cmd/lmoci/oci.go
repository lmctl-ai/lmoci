// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/lmctl-ai/lmcloud/hostkit/invoke"
	lmcode "github.com/lmctl-ai/lmcode-go"
	"github.com/lmctl-ai/lmoci/internal/membudget"
	"github.com/lmctl-ai/lmoci/internal/operations"
	ocischema "github.com/lmctl-ai/lmoci/schema"
)

// runOCICommand is the schema-described OCI SDK host. It is deliberately
// outside the shared cloud schema so adding OCI operations never changes the
// byte contract used by existing lmcloud scripts.
func runOCICommand(args []string, out io.Writer) int {
	if len(args) > 0 && args[0] == "oci" {
		args = args[1:]
	}
	if len(args) == 0 || args[0] == "--help" {
		fmt.Fprintln(out, `Usage:
  lmoci oci services
  lmoci oci describe SERVICE OPERATION
  lmoci oci [--live] [--allow-mutations] [--dry-run] call SERVICE OPERATION PARAMS [OPTIONS]
  lmoci oci [--live] [--allow-mutations] [--dry-run] --lmcode FILE
  lmoci oci --lmcode-schema [--json] | --lmcode-signatures [--without-std]`)
		return 0
	}
	live, allow, dry := false, false, false
	for len(args) > 0 && strings.HasPrefix(args[0], "--") && !invoke.IsInvocation(args) {
		switch args[0] {
		case "--live":
			live = true
		case "--allow-mutations":
			allow = true
		case "--dry-run":
			dry = true
		case "--lmcode-schema":
			if len(args) > 2 || (len(args) == 2 && args[1] != "--json") {
				return 2
			}
			_, _ = out.Write(ocischema.Operations)
			return 0
		case "--lmcode-signatures":
			if len(args) > 2 || (len(args) == 2 && args[1] != "--without-std") {
				return 2
			}
			withoutStd := len(args) == 2
			for _, sig := range ociSignatures(withoutStd) {
				fmt.Fprintln(out, sig)
			}
			return 0
		default:
			fmt.Fprintf(out, "error: unknown oci option %s\n", args[0])
			return 2
		}
		args = args[1:]
	}
	// An OCI lmcode program uses the same invocation manifest and result-frame
	// protocol as the shared cloud host, with an additional oci.call method.
	if len(args) > 0 && invoke.IsInvocation(args) {
		return runOCILmcode(args, out, live, allow, dry)
	}
	if len(args) == 1 && args[0] == "services" {
		_ = json.NewEncoder(out).Encode(operations.Services())
		return 0
	}
	if len(args) == 3 && args[0] == "describe" {
		desc, ok := operations.Describe(args[1], args[2])
		if !ok {
			fmt.Fprintln(out, "error: unknown OCI operation")
			return 1
		}
		_ = json.NewEncoder(out).Encode(desc)
		return 0
	}
	if len(args) < 4 || len(args) > 5 || args[0] != "call" {
		fmt.Fprintln(out, "error: expected call SERVICE OPERATION PARAMS [OPTIONS]")
		return 2
	}
	params, options := args[3], "{}"
	if params == "-" {
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 2<<20+1))
		if err != nil {
			fmt.Fprintln(out, "error: reading params:", err)
			return 2
		}
		if len(b) > 2<<20 {
			fmt.Fprintln(out, "error: params exceeds 2 MiB")
			return 2
		}
		params = string(b)
	}
	if len(args) > 4 {
		options = args[4]
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	result := operations.Execute(ctx, os.Getenv, live, allow, dry, args[1], args[2], params, options)
	fmt.Fprintln(out, result)
	var status struct {
		OK bool `json:"ok"`
	}
	if json.Unmarshal([]byte(result), &status) != nil || !status.OK {
		return 1
	}
	return 0
}

func ociSignatures(withoutStd bool) []string {
	reg := lmcode.NewRegistry()
	if withoutStd {
		reg = lmcode.NewRegistryWithoutStd()
	}
	_ = reg.Context("oci", "Cloud")
	_ = reg.Method("Cloud", "call", []string{"string", "string", "string", "string"}, "string", func(any, []lmcode.Value) (lmcode.Value, error) { return lmcode.String(""), nil })
	if withoutStd {
		return reg.HostSignatures()
	}
	return reg.Signatures()
}

type ociCallHost struct{ live, allowMutations, dry bool }

func runOCILmcode(args []string, out io.Writer, live, allow, dry bool) int {
	if _, err := membudget.InitFromEnv(); err != nil {
		return invoke.Failure("cli", err)
	}
	inv, err := invoke.ParseArgs(args)
	if err != nil {
		return invoke.Failure("cli", err)
	}
	signalCtx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	reg := lmcode.NewRegistry()
	if err := reg.Context("oci", "Cloud"); err != nil {
		return invoke.Failure("app", lmcode.NewError(lmcode.APP_FAIL, err.Error()))
	}
	call := func(self any, values []lmcode.Value) (lmcode.Value, error) {
		if len(values) != 4 {
			return lmcode.None(), lmcode.NewHostError("oci.call: expected service, operation, params and options")
		}
		h := self.(*ociCallHost)
		result := operations.Execute(signalCtx, os.Getenv, h.live, h.allowMutations, h.dry, values[0].Str, values[1].Str, values[2].Str, values[3].Str)
		return lmcode.String(result), nil
	}
	if err := reg.Method("Cloud", "call", []string{"string", "string", "string", "string"}, "string", call, lmcode.Dry[lmcode.Method](call)); err != nil {
		return invoke.Failure("app", lmcode.NewError(lmcode.APP_FAIL, err.Error()))
	}
	contract, err := lmcode.ResultContractFromSchema(ocischema.Operations)
	if err != nil {
		return invoke.Failure("load", err)
	}
	ctx := lmcode.NewContext()
	host := &ociCallHost{live: live, allowMutations: allow, dry: inv.Dry || dry}
	ctx.Set("oci", host)
	runner := &invoke.Runner{Results: inv.Results, Registry: reg, Schema: ocischema.Operations, Contract: contract, Context: ctx, Order: inv.Order, Builder: inv.Builder, Dry: inv.Dry || dry, Out: out, Hooks: invoke.Hooks{BeforeRun: membudget.ResetRun, StartWatchdog: membudget.StartWatchdog}}
	return runner.Execute()
}
