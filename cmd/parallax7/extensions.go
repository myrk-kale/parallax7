package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/myrk-kale/parallax7/internal/builtin"
	"github.com/myrk-kale/parallax7/internal/preset"
)

type stringListFlag []string

func (f *stringListFlag) String() string { return strings.Join(*f, ",") }

func (f *stringListFlag) Set(v string) error {
	*f = append(*f, v)
	return nil
}

// resolveActivations combines an optional preset, --ext flags, and --ext-param
// overrides into an ordered list of built-in extension activations.
func resolveActivations(presetName string, extSpecs, extParams []string) ([]builtin.Activation, *int, error) {
	var base []builtin.Activation
	var presetPort *int
	if strings.TrimSpace(presetName) != "" {
		p, err := preset.Load(presetName)
		if err != nil {
			return nil, nil, err
		}
		base = p.Extensions
		presetPort = p.Port
	}

	var extra []builtin.Activation
	for _, raw := range extSpecs {
		acts, err := builtin.ParseSpecs(raw)
		if err != nil {
			return nil, nil, err
		}
		extra = append(extra, acts...)
	}

	merged := preset.MergeActivations(base, extra)

	for _, raw := range extParams {
		left, val, ok := strings.Cut(raw, "=")
		if !ok {
			return nil, nil, fmt.Errorf("invalid --ext-param %q, expected <extension>.<param>=<value>", raw)
		}
		extName, key, ok := strings.Cut(strings.TrimSpace(left), ".")
		if !ok || extName == "" || key == "" {
			return nil, nil, fmt.Errorf("invalid --ext-param %q, expected <extension>.<param>=<value>", raw)
		}
		idx := -1
		for i := range merged {
			if merged[i].ID == extName || merged[i].Name == extName {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nil, nil, fmt.Errorf("--ext-param targets %q which is not enabled (enable it with --ext %s or a preset)", extName, extName)
		}
		if err := builtin.ApplyParam(&merged[idx], strings.TrimSpace(key), strings.TrimSpace(val)); err != nil {
			return nil, nil, err
		}
	}
	return merged, presetPort, nil
}

func extensionsCmd(args []string, out io.Writer) error {
	if len(args) > 0 && args[0] == "list" {
		args = args[1:]
	}
	if len(args) > 1 {
		return errors.New("usage: parallax7 extensions [name]")
	}
	if len(args) == 1 {
		spec, ok := builtin.Lookup(args[0])
		if !ok {
			return fmt.Errorf("unknown built-in extension %q (available: %s)", args[0], strings.Join(builtin.Names(), ", "))
		}
		printExtensionSpec(out, spec)
		return nil
	}
	for i, spec := range builtin.List() {
		if i > 0 {
			fmt.Fprintln(out)
		}
		printExtensionSpec(out, spec)
	}
	return nil
}

func printExtensionSpec(out io.Writer, spec builtin.Spec) {
	fmt.Fprintf(out, "%s (default priority %d)\n  %s\n", spec.Name, spec.DefaultPriority, spec.Summary)
	if len(spec.Params) == 0 {
		return
	}
	fmt.Fprintln(out, "  Params:")
	for _, p := range spec.Params {
		fmt.Fprintf(out, "    %-20s %-8s default=%v  %s\n", p.Name, p.Type, formatDefault(p.Default), p.Description)
	}
	fmt.Fprintf(out, "    %-20s %-8s default=all LLM routes  Comma-separated routes to restrict this extension.\n", "routes", "strings")
	fmt.Fprintf(out, "    %-20s %-8s default=%d  Execution priority (lower runs first on requests).\n", "priority", "int", spec.DefaultPriority)
	fmt.Fprintf(out, "    %-20s %-8s default=false  Continue without this extension on error.\n", "fail_open", "bool")
}

func formatDefault(v any) string {
	switch x := v.(type) {
	case string:
		if x == "" {
			return `""`
		}
		if len(x) > 48 {
			return fmt.Sprintf("%q", x[:45]+"...")
		}
		return fmt.Sprintf("%q", x)
	case []string:
		if len(x) == 0 {
			return "[]"
		}
		return "[" + strings.Join(x, ",") + "]"
	default:
		return fmt.Sprintf("%v", x)
	}
}

func presetCmd(args []string, validRoutes map[string]bool, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: parallax7 preset <list|show|create|delete> [args]")
	}
	switch args[0] {
	case "list":
		if len(args) != 1 {
			return errors.New("usage: parallax7 preset list")
		}
		list, err := preset.List()
		if err != nil {
			return err
		}
		for _, p := range list {
			source := "user"
			if p.BuiltIn {
				source = "built-in"
			}
			extNames := make([]string, 0, len(p.Extensions))
			for _, e := range p.Extensions {
				extNames = append(extNames, e.Name)
			}
			fmt.Fprintf(out, "%-16s [%-8s]  extensions=%s", p.Name, source, strings.Join(extNames, ","))
			if p.Description != "" {
				fmt.Fprintf(out, "  — %s", p.Description)
			}
			fmt.Fprintln(out)
		}
		return nil

	case "show":
		if len(args) != 2 {
			return errors.New("usage: parallax7 preset show <name>")
		}
		p, err := preset.Load(args[1])
		if err != nil {
			return err
		}
		data, err := json.MarshalIndent(p, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintln(out, string(data))
		return nil

	case "create":
		return presetCreateCmd(args[1:], validRoutes, out)

	case "delete", "rm":
		if len(args) != 2 {
			return errors.New("usage: parallax7 preset delete <name>")
		}
		if err := preset.Delete(args[1]); err != nil {
			return err
		}
		fmt.Fprintf(out, "deleted preset %q\n", args[1])
		return nil

	default:
		return fmt.Errorf("unknown preset subcommand %q (expected list, show, create, or delete)", args[0])
	}
}

func presetCreateCmd(args []string, validRoutes map[string]bool, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: parallax7 preset create <name> [--description text] [--from preset] [--port N] [--ext spec]... [--ext-param ext.k=v]... [--force]")
	}
	// Support placing <name> either before flags (natural POSIX CLI) or after flags.
	var name string
	flagArgs := args
	if !strings.HasPrefix(args[0], "-") {
		name = args[0]
		flagArgs = args[1:]
	}

	fs := flag.NewFlagSet("preset create", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	description := fs.String("description", "", "short preset description")
	fromPreset := fs.String("from", "", "base preset to clone and customize")
	port := fs.Int("port", -1, "optional default gateway port for this preset")
	force := fs.Bool("force", false, "overwrite an existing user preset")
	var exts stringListFlag
	var params stringListFlag
	fs.Var(&exts, "ext", "built-in extension spec")
	fs.Var(&params, "ext-param", "built-in extension parameter override (ext.key=value)")
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	if name == "" {
		if fs.NArg() != 1 {
			return errors.New("usage: parallax7 preset create <name> [--description text] [--from preset] [--ext spec]... [--ext-param ext.k=v]... [--force]")
		}
		name = fs.Arg(0)
	} else if fs.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}

	acts, basePort, err := resolveActivations(*fromPreset, exts, params)
	if err != nil {
		return err
	}
	p := preset.Preset{
		Version:     preset.Version,
		Name:        name,
		Description: *description,
		Port:        basePort,
		Extensions:  acts,
	}
	if *port >= 0 {
		v := *port
		p.Port = &v
	}
	path, err := preset.Save(p, *force, validRoutes)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "saved preset %q to %s\n", name, path)
	return nil
}
