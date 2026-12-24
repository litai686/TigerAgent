package config

import (
	"context"
	"fmt"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/env"
	"github.com/tigerAgent/tigerAgent/internal/shell"
)

const resolveTimeout = 5 * time.Minute

type VariableResolver interface {
	ResolveValue(value string) (string, error)
}

type identityResolver struct{}

func (identityResolver) ResolveValue(value string) (string, error) {
	return value, nil
}

func IdentityResolver() VariableResolver {
	return identityResolver{}
}

type Expander func(ctx context.Context, value string, env []string) (string, error)

type ShellResolverOption func(*shellVariableResolver)

func WithExpander(e Expander) ShellResolverOption {
	return func(r *shellVariableResolver) {
		if e != nil {
			r.expand = e
		}
	}
}

type shellVariableResolver struct {
	env    env.Env
	expand Expander
}

func NewShellVariableResolver(e env.Env, opts ...ShellResolverOption) VariableResolver {
	r := &shellVariableResolver{
		env:    e,
		expand: shell.ExpandValue,
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

func (r *shellVariableResolver) ResolveValue(value string) (string, error) {
	if value == "$" {
		return "", fmt.Errorf("invalid value format: %s", value)
	}

	ctx, cancel := context.WithTimeout(context.Background(), resolveTimeout)
	defer cancel()

	out, err := r.expand(ctx, value, r.env.Env())
	if err != nil {
		return "", sanitizeResolveError(value, err)
	}
	return out, nil
}

const maxResolveErrBytes = 512

func sanitizeResolveError(template string, err error) error {
	if err == nil {
		return nil
	}
	return &resolveError{
		template: template,
		msg:      scrubErrorMessage(err.Error()),
		inner:    err,
	}
}

type resolveError struct {
	template string
	msg      string
	inner    error
}

func (e *resolveError) Error() string {
	return fmt.Sprintf("resolving %q: %s", e.template, e.msg)
}

func (e *resolveError) Unwrap() error { return e.inner }

func scrubErrorMessage(s string) string {
	if len(s) > maxResolveErrBytes {
		s = s[:maxResolveErrBytes]
	}
	out := make([]byte, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\t' || c == '\n' || (c >= 0x20 && c < 0x7f) {
			out[i] = c
			continue
		}
		out[i] = '?'
	}
	return string(out)
}
