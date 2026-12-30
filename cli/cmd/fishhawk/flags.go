package main

import (
	"flag"
	"strings"
)

// parseIntermixed parses args against fs, collecting positional arguments
// that halt the standard flag parser and resuming on the remaining args so
// that flags and positionals may appear in any order.
//
// Relies on flag.FlagSet.Parse halting (without returning an error) at the
// first non-flag argument and populating FlagSet.Args() with that argument
// and everything that follows. The loop continues while the first remaining
// argument looks like a positional (does not start with '-').
func parseIntermixed(fs *flag.FlagSet, args []string) ([]string, error) {
	var positionals []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		remaining := fs.Args()
		if len(remaining) == 0 || remaining[0][0] == '-' {
			break
		}
		positionals = append(positionals, remaining[0])
		args = remaining[1:]
	}
	return positionals, nil
}

// parseInboxFlags lets FlagSet consume one flag and its value at a time.
// This keeps a value of "--" distinct from the end of options and preserves
// every positional, including empty arguments and a lone dash.
func parseInboxFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for len(args) > 0 {
		arg := args[0]
		if arg == "--" {
			return append(pos, args[1:]...), nil
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			pos = append(pos, arg)
			args = args[1:]
			continue
		}
		n := 1
		name, _, inline := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-"), "=")
		if f := fs.Lookup(name); f != nil && !inline && len(args) > 1 {
			if b, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !b.IsBoolFlag() {
				n++
			}
		}
		if err := fs.Parse(args[:n]); err != nil {
			return nil, err
		}
		args = args[n:]
	}
	return pos, nil
}
