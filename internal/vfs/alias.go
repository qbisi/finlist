package vfs

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path"
	"strings"

	"github.com/qbisi/finlist/internal/config"
)

type aliasDepthKey struct{}

const maxAliasDepth = 8

// AliasDriver is a union/aliasing VFS driver delegating to target paths on a parent *VFS.
// Targets support "/real/path" and "name:/real/path" entries:
//   - When all targets resolve to a single group name, they are unioned directly at "/".
//   - When targets span multiple group names, each group appears as a top-level virtual directory.
type AliasDriver struct {
	name       string
	policy     string // "first" | "random"
	vfs        *VFS
	groupOrder []string
	groups     map[string][]string
}

// NewAliasDriver constructs an AliasDriver over parent *VFS.
func NewAliasDriver(cfg config.MountConfig, v *VFS) (*AliasDriver, error) {
	if v == nil {
		return nil, fmt.Errorf("alias driver %q: nil VFS", cfg.Name)
	}
	if len(cfg.Targets) == 0 {
		return nil, fmt.Errorf("alias driver %q: at least one target is required", cfg.Name)
	}
	policy := strings.ToLower(strings.TrimSpace(cfg.Policy))
	if policy == "" {
		policy = "first"
	}
	if policy != "first" && policy != "random" {
		return nil, fmt.Errorf("alias driver %q: unsupported policy %q", cfg.Name, cfg.Policy)
	}

	groupOrder := make([]string, 0, len(cfg.Targets))
	groups := make(map[string][]string)

	for _, raw := range cfg.Targets {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		groupName, targetPath := parseAliasTarget(raw)
		if _, exists := groups[groupName]; !exists {
			groupOrder = append(groupOrder, groupName)
		}
		groups[groupName] = append(groups[groupName], targetPath)
	}
	if len(groupOrder) == 0 {
		return nil, fmt.Errorf("alias driver %q: no valid targets", cfg.Name)
	}

	return &AliasDriver{
		name:       cfg.Name,
		policy:     policy,
		vfs:        v,
		groupOrder: groupOrder,
		groups:     groups,
	}, nil
}

func parseAliasTarget(raw string) (groupName, targetPath string) {
	if before, after, ok := strings.Cut(raw, ":"); ok && before != "" && !strings.Contains(before, "/") {
		return strings.TrimSpace(before), CleanPath(after)
	}
	cleaned := CleanPath(raw)
	base := path.Base(cleaned)
	if base == "/" || base == "." || base == "" {
		base = "root"
	}
	return base, cleaned
}

func (d *AliasDriver) Name() string { return d.name }
func (d *AliasDriver) Type() string { return "alias" }

func (d *AliasDriver) enter(ctx context.Context) (context.Context, error) {
	depth, _ := ctx.Value(aliasDepthKey{}).(int)
	if depth >= maxAliasDepth {
		return ctx, fmt.Errorf("alias driver %q: maximum alias recursion depth exceeded", d.name)
	}
	return context.WithValue(ctx, aliasDepthKey{}, depth+1), nil
}

func (d *AliasDriver) resolveTargets(relPath string) (targets []string, subPath string) {
	cleanRel := CleanPath(relPath)
	if len(d.groupOrder) == 1 {
		return d.groups[d.groupOrder[0]], cleanRel
	}
	trimmed := strings.TrimPrefix(cleanRel, "/")
	if trimmed == "" {
		return nil, "/"
	}
	groupName, rest, hasRest := strings.Cut(trimmed, "/")
	targets = d.groups[groupName]
	if !hasRest || rest == "" {
		return targets, "/"
	}
	return targets, "/" + rest
}

func (d *AliasDriver) List(ctx context.Context, relPath string) ([]Obj, error) {
	ctx, err := d.enter(ctx)
	if err != nil {
		return nil, err
	}
	cleanRel := CleanPath(relPath)

	// Multiple named groups at root: list virtual group folders.
	if len(d.groupOrder) > 1 && cleanRel == "/" {
		objs := make([]Obj, 0, len(d.groupOrder))
		for _, g := range d.groupOrder {
			objs = append(objs, Obj{
				ID:    "/" + g,
				Name:  g,
				Path:  "/" + g,
				IsDir: true,
			})
		}
		return objs, nil
	}

	targets, subPath := d.resolveTargets(cleanRel)
	if len(targets) == 0 {
		return nil, ErrNotFound
	}

	seen := make(map[string]struct{})
	merged := make([]Obj, 0)
	anyOK := false
	var lastErr error

	for _, target := range targets {
		targetPath := joinVFSPath(target, subPath)
		items, err := d.vfs.List(ctx, targetPath)
		if err != nil {
			lastErr = err
			continue
		}
		anyOK = true
		for _, item := range items {
			if _, dup := seen[item.Name]; dup {
				continue // first-wins deduplication
			}
			seen[item.Name] = struct{}{}
			cp := item
			cp.Path = path.Join(cleanRel, item.Name)
			merged = append(merged, cp)
		}
	}

	if !anyOK {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, ErrNotFound
	}
	return merged, nil
}

func (d *AliasDriver) Get(ctx context.Context, relPath string) (Obj, error) {
	ctx, err := d.enter(ctx)
	if err != nil {
		return Obj{}, err
	}
	cleanRel := CleanPath(relPath)
	if cleanRel == "/" {
		return Obj{
			ID:    "/",
			Name:  "/",
			Path:  "/",
			IsDir: true,
		}, nil
	}

	if len(d.groupOrder) > 1 {
		trimmed := strings.TrimPrefix(cleanRel, "/")
		if !strings.Contains(trimmed, "/") {
			if _, ok := d.groups[trimmed]; ok {
				return Obj{
					ID:    "/" + trimmed,
					Name:  trimmed,
					Path:  "/" + trimmed,
					IsDir: true,
				}, nil
			}
			return Obj{}, ErrNotFound
		}
	}

	targets, subPath := d.resolveTargets(cleanRel)
	if len(targets) == 0 {
		return Obj{}, ErrNotFound
	}

	var lastErr error
	for _, target := range targets {
		targetPath := joinVFSPath(target, subPath)
		obj, err := d.vfs.Get(ctx, targetPath)
		if err != nil {
			lastErr = err
			continue
		}
		obj.Path = cleanRel
		return obj, nil
	}
	if lastErr != nil {
		return Obj{}, lastErr
	}
	return Obj{}, ErrNotFound
}

func (d *AliasDriver) Link(ctx context.Context, obj Obj) (*Link, error) {
	ctx, err := d.enter(ctx)
	if err != nil {
		return nil, err
	}
	if obj.IsDir {
		return nil, ErrNotFile
	}

	targets, subPath := d.resolveTargets(obj.Path)
	if len(targets) == 0 {
		return nil, ErrNotFound
	}

	candidates := make([]string, len(targets))
	copy(candidates, targets)
	if d.policy == "random" && len(candidates) > 1 {
		rand.Shuffle(len(candidates), func(i, j int) {
			candidates[i], candidates[j] = candidates[j], candidates[i]
		})
	}

	var errs []error
	for _, target := range candidates {
		targetPath := joinVFSPath(target, subPath)
		link, err := d.vfs.Link(ctx, targetPath)
		if err == nil {
			return link, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", targetPath, err))
	}
	if len(errs) == 1 {
		return nil, errs[0]
	}
	return nil, errors.Join(errs...)
}
