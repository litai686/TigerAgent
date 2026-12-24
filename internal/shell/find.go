package shell

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/u-root/u-root/pkg/ls"
	"mvdan.cc/sh/v3/interp"
)

var findFileTypes = map[string]os.FileMode{
	"f":         0,
	"file":      0,
	"d":         os.ModeDir,
	"directory": os.ModeDir,
	"s":         os.ModeSocket,
	"p":         os.ModeNamedPipe,
	"l":         os.ModeSymlink,
	"c":         os.ModeCharDevice | os.ModeDevice,
	"b":         os.ModeDevice,
}

func findHandler() func(next interp.ExecHandlerFunc) interp.ExecHandlerFunc {
	return func(next interp.ExecHandlerFunc) interp.ExecHandlerFunc {
		return func(ctx context.Context, args []string) error {
			if len(args) == 0 || args[0] != "find" {
				return next(ctx, args)
			}
			return runFind(ctx, args[1:])
		}
	}
}

type findOptions struct {
	roots    []string
	name     string
	iname    string
	types    []os.FileMode
	perm     int
	long     bool
	maxDepth int
	minDepth int
}

func parseFindArgs(args []string) (*findOptions, error) {
	opts := &findOptions{perm: -1, maxDepth: -1}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "" || !strings.HasPrefix(arg, "-") || arg == "-" {
			opts.roots = append(opts.roots, arg)
			continue
		}
		name, inline, hasInline := strings.Cut(arg, "=")
		value := func() (string, error) {
			if hasInline {
				return inline, nil
			}
			if i+1 >= len(args) {
				return "", fmt.Errorf("find: missing argument to %s", name)
			}
			i++
			return args[i], nil
		}
		switch name {
		case "-name":
			v, err := value()
			if err != nil {
				return nil, err
			}
			opts.name = v
		case "-iname":
			v, err := value()
			if err != nil {
				return nil, err
			}
			opts.iname = v
		case "-type":
			v, err := value()
			if err != nil {
				return nil, err
			}
			for _, part := range strings.Split(v, ",") {
				t, ok := findFileTypes[part]
				if !ok {
					return nil, fmt.Errorf("find: %q is not a valid file type", part)
				}
				opts.types = append(opts.types, t)
			}
		case "-mode":
			v, err := value()
			if err != nil {
				return nil, err
			}
			n, err := strconv.ParseInt(v, 0, 32)
			if err != nil {
				return nil, fmt.Errorf("find: invalid mode %q", v)
			}
			opts.perm = int(n)
		case "-maxdepth":
			v, err := value()
			if err != nil {
				return nil, err
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return nil, fmt.Errorf("find: invalid argument %q to -maxdepth", v)
			}
			opts.maxDepth = n
		case "-mindepth":
			v, err := value()
			if err != nil {
				return nil, err
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return nil, fmt.Errorf("find: invalid argument %q to -mindepth", v)
			}
			opts.minDepth = n
		case "-l":
			opts.long = true
		case "-d", "-print":
		default:
			return nil, fmt.Errorf("find: unsupported predicate %q", arg)
		}
	}
	if len(opts.roots) == 0 {
		opts.roots = []string{"."}
	}
	return opts, nil
}

func runFind(ctx context.Context, args []string) error {
	opts, err := parseFindArgs(args)
	if err != nil {
		return err
	}

	hc := interp.HandlerCtx(ctx)
	long := ls.LongStringer{Human: true, Name: ls.NameStringer{}}
	hadErr := false

	for _, root := range opts.roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		rootPath := root
		if !filepath.IsAbs(rootPath) && hc.Dir != "" {
			rootPath = filepath.Join(hc.Dir, rootPath)
		}
		err := filepath.WalkDir(rootPath, func(path string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				fmt.Fprintf(hc.Stderr, "%s: %v\n", path, walkErr)
				hadErr = true
				return nil
			}
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			depth := findDepth(rootPath, path)
			info, ierr := d.Info()
			if ierr != nil {
				fmt.Fprintf(hc.Stderr, "%s: %v\n", path, ierr)
				hadErr = true
			} else if depth >= opts.minDepth && findMatches(path, info, opts) {
				if opts.long {
					rec := ls.FromOSFileInfo(path, info)
					rec.Name = path
					fmt.Fprintf(hc.Stdout, "%s\n", long.FileString(rec))
				} else {
					fmt.Fprintf(hc.Stdout, "%s\n", path)
				}
			}
			if d.IsDir() && opts.maxDepth >= 0 && depth >= opts.maxDepth {
				return filepath.SkipDir
			}
			return nil
		})
		if err != nil {
			return err
		}
	}

	if hadErr {
		return interp.ExitStatus(1)
	}
	return nil
}

func findDepth(root, path string) int {
	if path == root {
		return 0
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return 0
	}
	return strings.Count(rel, string(filepath.Separator)) + 1
}

func findMatches(path string, info os.FileInfo, opts *findOptions) bool {
	if len(opts.types) > 0 {
		mt := info.Mode() & os.ModeType
		matched := false
		for _, t := range opts.types {
			if mt == t {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if opts.perm != -1 && info.Mode()&os.ModePerm != os.FileMode(opts.perm) {
		return false
	}
	base := filepath.Base(path)
	if opts.name != "" {
		if m, err := filepath.Match(opts.name, base); err != nil || !m {
			return false
		}
	}
	if opts.iname != "" {
		if m, err := filepath.Match(strings.ToLower(opts.iname), strings.ToLower(base)); err != nil || !m {
			return false
		}
	}
	return true
}
