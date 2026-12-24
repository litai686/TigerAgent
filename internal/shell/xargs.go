package shell

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"mvdan.cc/sh/v3/interp"
)

func xargsHandler() func(next interp.ExecHandlerFunc) interp.ExecHandlerFunc {
	return func(next interp.ExecHandlerFunc) interp.ExecHandlerFunc {
		return func(ctx context.Context, args []string) error {
			if len(args) == 0 || args[0] != "xargs" {
				return next(ctx, args)
			}
			normalized, err := normalizeXargsArgs(args[1:])
			if err != nil {
				return err
			}
			return next(ctx, append([]string{args[0]}, normalized...))
		}
	}
}

func normalizeXargsArgs(args []string) ([]string, error) {
	out := make([]string, 0, len(args))
	nValue := func(i *int, attached string) (string, error) {
		if attached == "" {
			if *i+1 >= len(args) {
				return "", fmt.Errorf("xargs: option -n requires an argument")
			}
			*i++
			return args[*i], nil
		}
		return strings.TrimPrefix(attached, "="), nil
	}
	appendN := func(value string) error {
		n, err := strconv.Atoi(value)
		if err != nil || n <= 0 {
			return fmt.Errorf("xargs: -n requires a positive integer, got %q", value)
		}
		out = append(out, "-n", value)
		return nil
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "" || arg == "-" || arg[0] != '-' {
			out = append(out, args[i:]...)
			return out, nil
		}
		if arg == "--" {
			out = append(out, args[i:]...)
			return out, nil
		}
		if strings.HasPrefix(arg, "--") {
			if arg == "--n" || strings.HasPrefix(arg, "--n=") {
				value, err := nValue(&i, strings.TrimPrefix(arg, "--n"))
				if err != nil {
					return nil, err
				}
				if err := appendN(value); err != nil {
					return nil, err
				}
				continue
			}
			out = append(out, arg)
			continue
		}
		cluster := arg[1:]
		for j := 0; j < len(cluster); j++ {
			if cluster[j] != 'n' {
				out = append(out, "-"+string(cluster[j]))
				continue
			}
			value, err := nValue(&i, cluster[j+1:])
			if err != nil {
				return nil, err
			}
			if err := appendN(value); err != nil {
				return nil, err
			}
			break
		}
	}
	return out, nil
}
