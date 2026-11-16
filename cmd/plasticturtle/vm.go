package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/kenkeiter/plasticturtle/internal/headless"
)

// The `vm` command group: held VMs keyed by a caller's --key, for programs
// rather than people. doc/headless-contract.md is its specification.
//
// Every outcome goes through emit. Under --json that is exactly one JSON
// document on stdout — the result, or {"error":{"code","message"}} — and exit
// status 0 or 1. Usage errors included, which is why the group prints its own
// errors instead of leaving them to cobra.

// newVMEnv opens the real collaborators; tests replace it.
var newVMEnv = openVMEnv

func newVMCmd() *cobra.Command {
	vm := &cobra.Command{
		Use:   "vm",
		Short: "Headless VMs held by caller key (see doc/headless-contract.md)",
		Long: "Held VMs for programs: a clone the caller owns by --key, with no shell,\n" +
			"project file or trust prompt. Every verb takes --json. A stopped VM keeps\n" +
			"its disk; only `vm delete` removes it.",
		SilenceErrors: true,
		SilenceUsage:  true,
		Args:          cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 && !jsonOutput() {
				return cmd.Help()
			}
			return emit(cmd, nil, headless.Errorf(headless.CodeUsage, "unknown vm command %q", strings.Join(args, " ")))
		},
	}
	vm.SetFlagErrorFunc(usageError)

	var createKey, createConfig string
	create := vmVerb("create", "Clone an image and boot it, held under --key", func(cmd *cobra.Command) (any, error) {
		if err := needKey(createKey); err != nil {
			return nil, err
		}
		if createConfig == "" {
			return nil, headless.Errorf(headless.CodeUsage, "--config - is required")
		}
		cfg, err := readConfig(cmd, createConfig, true)
		if err != nil {
			return nil, err
		}
		return withEnv(func(v *vmEnv) (any, error) { return v.create(cmd.Context(), createKey, cfg) })
	})
	create.Flags().StringVar(&createKey, "key", "", "caller's key for the vm (1-256 bytes)")
	create.Flags().StringVar(&createConfig, "config", "", "read the config from stdin (-)")

	var startKey, startConfig string
	start := vmVerb("start", "Boot a stopped held vm", func(cmd *cobra.Command) (any, error) {
		if err := needKey(startKey); err != nil {
			return nil, err
		}
		var cfg *headless.Config
		if startConfig != "" {
			c, err := readConfig(cmd, startConfig, false)
			if err != nil {
				return nil, err
			}
			cfg = c
		}
		return withEnv(func(v *vmEnv) (any, error) { return v.start(cmd.Context(), startKey, cfg) })
	})
	start.Flags().StringVar(&startKey, "key", "", "the vm's key")
	start.Flags().StringVar(&startConfig, "config", "", "read a replacement config from stdin (-)")

	keyed := func(use, short string, run func(v *vmEnv, cmd *cobra.Command, key string) (any, error)) *cobra.Command {
		var key string
		c := vmVerb(use, short, func(cmd *cobra.Command) (any, error) {
			if err := needKey(key); err != nil {
				return nil, err
			}
			return withEnv(func(v *vmEnv) (any, error) { return run(v, cmd, key) })
		})
		c.Flags().StringVar(&key, "key", "", "the vm's key")
		return c
	}

	vm.AddCommand(
		create,
		start,
		keyed("stop", "Shut a held vm down, keeping its disk", func(v *vmEnv, cmd *cobra.Command, key string) (any, error) {
			return v.stop(cmd.Context(), key)
		}),
		keyed("delete", "Stop a held vm and delete its clone", func(v *vmEnv, cmd *cobra.Command, key string) (any, error) {
			return v.delete(cmd.Context(), key)
		}),
		keyed("get", "Describe a held vm", func(v *vmEnv, cmd *cobra.Command, key string) (any, error) {
			return v.get(cmd.Context(), key)
		}),
		vmVerb("list", "Describe every held vm", func(cmd *cobra.Command) (any, error) {
			return withEnv(func(v *vmEnv) (any, error) { return v.list(cmd.Context()) })
		}),
		newVMExecCmd(),
		vmVerb("version", "Report the plasticturtle, contract and tart versions", func(cmd *cobra.Command) (any, error) {
			return withEnv(func(v *vmEnv) (any, error) { return v.version(cmd.Context()) })
		}),
	)
	return vm
}

// vmVerb builds one verb whose result, success or failure, goes through emit.
func vmVerb(use, short string, run func(cmd *cobra.Command) (any, error)) *cobra.Command {
	c := &cobra.Command{
		Use:           use,
		Short:         short,
		SilenceErrors: true,
		SilenceUsage:  true,
		Args:          cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return emit(cmd, nil, headless.Errorf(headless.CodeUsage, "unexpected argument %q", args[0]))
			}
			out, err := run(cmd)
			return emit(cmd, out, err)
		},
	}
	c.SetFlagErrorFunc(usageError)
	return c
}

func usageError(cmd *cobra.Command, err error) error {
	return emit(cmd, nil, headless.Errorf(headless.CodeUsage, "%v", err))
}

func needKey(key string) error {
	if key == "" {
		return headless.Errorf(headless.CodeUsage, "--key is required")
	}
	return headless.ValidateKey(key)
}

func readConfig(cmd *cobra.Command, src string, requireImage bool) (*headless.Config, error) {
	if src != "-" {
		return nil, headless.Errorf(headless.CodeUsage, "--config takes only - (stdin), got %q", src)
	}
	return headless.ParseConfig(cmd.InOrStdin(), requireImage)
}

func withEnv(fn func(v *vmEnv) (any, error)) (any, error) {
	v, err := newVMEnv()
	if err != nil {
		return nil, internalf("%v", err)
	}
	return fn(v)
}

// jsonOutput reports whether --json was asked for. A flag-parse failure stops
// pflag before it reaches a later --json, so the raw arguments are consulted
// too: a usage error must be enveloped like any other.
func jsonOutput() bool {
	if global.JSON {
		return true
	}
	for _, a := range os.Args[1:] {
		if a == "--" {
			break
		}
		if a == "--json" || a == "--json=true" {
			return true
		}
	}
	return false
}

// emit writes a verb's outcome and sets the exit status. It returns nil so
// that cobra prints nothing more.
func emit(cmd *cobra.Command, out any, err error) error {
	stdout := cmd.OutOrStdout()
	if err != nil {
		exitStatus = 1
		if jsonOutput() {
			_ = json.NewEncoder(stdout).Encode(map[string]any{
				"error": map[string]string{"code": string(headless.CodeOf(err)), "message": err.Error()},
			})
			return nil
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "error: %s: %v\n", headless.CodeOf(err), err)
		return nil
	}
	if jsonOutput() {
		return json.NewEncoder(stdout).Encode(out)
	}
	return printHuman(stdout, out)
}

// printHuman renders a result for a person: a table for list, field lines for
// everything else. It is not part of the contract.
func printHuman(w io.Writer, out any) error {
	if views, ok := out.([]vmView); ok {
		if len(views) == 0 {
			_, err := fmt.Fprintln(w, "No held vms.")
			return err
		}
		tw := tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
		fmt.Fprintln(tw, "KEY\tNAME\tSTATE\tREADY\tIP")
		for _, v := range views {
			ip := "-"
			if v.IP != nil {
				ip = *v.IP
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%t\t%s\n", v.Key, v.Name, v.State, v.Ready, ip)
		}
		return tw.Flush()
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return err
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	names := make([]string, 0, len(fields))
	for k := range fields {
		names = append(names, k)
	}
	sort.Strings(names)
	tw := tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
	for _, k := range names {
		v := fields[k]
		if m, ok := v.(map[string]any); ok {
			b, _ := json.Marshal(m)
			v = string(b)
		}
		if v == nil {
			v = "-"
		}
		fmt.Fprintf(tw, "%s:\t%v\n", k, v)
	}
	return tw.Flush()
}
