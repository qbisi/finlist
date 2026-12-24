package vfs

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/qbisi/finlist/internal/config"
	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"
)

const (
	defaultCacheTTL = 5 * time.Minute
	defaultLinkTTL  = 35 * time.Minute
	maxWalkDepth    = 64
)

// Option configures a VFS instance.
type Option func(*VFS)

// WithClock overrides the clock used for cache and link TTL evaluation.
func WithClock(fn func() time.Time) Option {
	return func(v *VFS) {
		if fn != nil {
			v.now = fn
		}
	}
}

// WithOneDriveOptions appends extra options passed when constructing OneDrive drivers.
func WithOneDriveOptions(opts ...OneDriveOption) Option {
	return func(v *VFS) {
		v.odOpts = append(v.odOpts, opts...)
	}
}

// WithGDriveOptions appends extra options passed when constructing Google Drive drivers.
func WithGDriveOptions(opts ...GDriveOption) Option {
	return func(v *VFS) {
		v.gdOpts = append(v.gdOpts, opts...)
	}
}

// WithCloud189Options appends extra options passed when constructing Tianyi Cloud Drive (189Cloud) drivers.
func WithCloud189Options(opts ...Cloud189Option) Option {
	return func(v *VFS) {
		v.c189Opts = append(v.c189Opts, opts...)
	}
}

type dirCacheEntry struct {
	objs      []Obj
	expiresAt time.Time
}

type linkCacheEntry struct {
	link      *Link
	expiresAt time.Time
}

type mountEntry struct {
	cfg       config.MountConfig
	mountPath string
	driver    Driver
	limiter   *rate.Limiter
	cacheTTL  time.Duration
	linkTTL   time.Duration

	cacheMu   sync.RWMutex
	dirCache  map[string]dirCacheEntry
	linkCache map[string]linkCacheEntry

	dirGroup  singleflight.Group
	linkGroup singleflight.Group
}

func newMountEntry(cfg config.MountConfig, drv Driver) *mountEntry {
	cacheTTL := cfg.CacheTTL
	if cacheTTL <= 0 {
		cacheTTL = defaultCacheTTL
	}
	linkTTL := cfg.LinkTTL
	if linkTTL <= 0 {
		switch cfg.Type {
		case "gdrive":
			linkTTL = defaultGDriveLinkTTL
		case "189pc":
			linkTTL = defaultCloud189LinkTTL
		default:
			linkTTL = defaultLinkTTL
		}
	}

	var limiter *rate.Limiter
	if cfg.QPS > 0 {
		burst := int(math.Ceil(cfg.QPS))
		if burst < 1 {
			burst = 1
		}
		limiter = rate.NewLimiter(rate.Limit(cfg.QPS), burst)
	}

	return &mountEntry{
		cfg:       cfg,
		mountPath: CleanPath(cfg.MountPath),
		driver:    drv,
		limiter:   limiter,
		cacheTTL:  cacheTTL,
		linkTTL:   linkTTL,
		dirCache:  make(map[string]dirCacheEntry),
		linkCache: make(map[string]linkCacheEntry),
	}
}

func (m *mountEntry) waitRate(ctx context.Context) error {
	if m.limiter == nil {
		return ctx.Err()
	}
	return m.limiter.Wait(ctx)
}

// VFS provides unified read-only path routing, virtual directories, singleflight caching,
// and per-mount QPS rate limiting over all configured storage drivers.
type VFS struct {
	mu       sync.RWMutex
	mounts   []*mountEntry // sorted by descending len(mountPath)
	now      func() time.Time
	odOpts   []OneDriveOption
	gdOpts   []GDriveOption
	c189Opts []Cloud189Option
}

// NewEmpty creates a VFS with no pre-registered mounts (mounts may be added via Mount).
func NewEmpty(opts ...Option) *VFS {
	v := &VFS{
		now: time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(v)
		}
	}
	return v
}

// New initializes a VFS registry from config.MountConfig definitions and a TokenStore.
func New(mounts []config.MountConfig, store TokenStore, opts ...Option) (*VFS, error) {
	v := NewEmpty(opts...)

	// Register non-alias mounts first, then alias mounts.
	var aliasConfigs []config.MountConfig
	for _, cfg := range mounts {
		cfg.Type = strings.ToLower(strings.TrimSpace(cfg.Type))
		cfg.MountPath = CleanPath(cfg.MountPath)
		if cfg.Name == "" {
			cfg.Name = strings.Trim(cfg.MountPath, "/")
			if cfg.Name == "" {
				cfg.Name = "root"
			}
		}

		if cfg.Type == "alias" {
			aliasConfigs = append(aliasConfigs, cfg)
			continue
		}

		var (
			drv Driver
			err error
		)
		switch cfg.Type {
		case "local":
			drv, err = NewLocalDriver(cfg)
		case "onedrive":
			drv, err = NewOneDriveDriver(cfg, store, v.odOpts...)
		case "gdrive":
			cfg.Proxy = true
			drv, err = NewGDriveDriver(cfg, store, v.gdOpts...)
		case "189pc":
			drv, err = NewCloud189Driver(cfg, store, v.c189Opts...)
		default:
			return nil, fmt.Errorf("vfs: unsupported mount type %q for mount %q", cfg.Type, cfg.Name)
		}
		if err != nil {
			return nil, err
		}
		if err := v.Mount(cfg, drv); err != nil {
			return nil, err
		}
	}

	for _, cfg := range aliasConfigs {
		drv, err := NewAliasDriver(cfg, v)
		if err != nil {
			return nil, err
		}
		if err := v.Mount(cfg, drv); err != nil {
			return nil, err
		}
	}

	return v, nil
}

// Mount registers a driver at cfg.MountPath.
func (v *VFS) Mount(cfg config.MountConfig, drv Driver) error {
	if drv == nil {
		return errors.New("vfs: nil driver")
	}
	cfg.MountPath = CleanPath(cfg.MountPath)
	if cfg.Type == "" {
		cfg.Type = drv.Type()
	}
	if cfg.Name == "" {
		cfg.Name = drv.Name()
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	for _, existing := range v.mounts {
		if existing.mountPath == cfg.MountPath {
			return fmt.Errorf("vfs: duplicate mount_path %q", cfg.MountPath)
		}
	}

	v.mounts = append(v.mounts, newMountEntry(cfg, drv))
	sort.SliceStable(v.mounts, func(i, j int) bool {
		if len(v.mounts[i].mountPath) != len(v.mounts[j].mountPath) {
			return len(v.mounts[i].mountPath) > len(v.mounts[j].mountPath)
		}
		return v.mounts[i].mountPath < v.mounts[j].mountPath
	})
	return nil
}

// Mounts returns a snapshot of configured mounts.
func (v *VFS) Mounts() []config.MountConfig {
	v.mu.RLock()
	defer v.mu.RUnlock()
	out := make([]config.MountConfig, len(v.mounts))
	for i, m := range v.mounts {
		out[i] = m.cfg
	}
	return out
}

func mountStatusForEntry(m *mountEntry) MountStatus {
	if provider, ok := m.driver.(AuthStatusProvider); ok {
		st := provider.AuthStatus()
		if st.Name == "" {
			st.Name = m.cfg.Name
		}
		if st.MountPath == "" || st.MountPath == "/" {
			st.MountPath = m.mountPath
		}
		if st.Type == "" {
			st.Type = m.cfg.Type
		}
		return st
	}
	return MountStatus{
		Name:       m.cfg.Name,
		MountPath:  m.mountPath,
		Type:       m.cfg.Type,
		Authorized: true,
		NeedsAuth:  false,
	}
}

// ListMountStatuses returns public authorization status for every mounted driver,
// sorted by mount name. Non-OAuth mounts (local, alias) report Authorized: true, NeedsAuth: false.
func (v *VFS) ListMountStatuses() []MountStatus {
	v.mu.RLock()
	entries := make([]*mountEntry, len(v.mounts))
	copy(entries, v.mounts)
	v.mu.RUnlock()

	out := make([]MountStatus, len(entries))
	for i, m := range entries {
		out[i] = mountStatusForEntry(m)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

func (v *VFS) findMountByName(mountName string) *mountEntry {
	mountName = strings.TrimSpace(mountName)
	if mountName == "" {
		return nil
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	for _, m := range v.mounts {
		if m.cfg.Name == mountName {
			return m
		}
	}
	for _, m := range v.mounts {
		if strings.EqualFold(m.cfg.Name, mountName) {
			return m
		}
	}
	return nil
}

// MountStatus returns the public authorization status of a single mount by name.
func (v *VFS) MountStatus(mountName string) (MountStatus, error) {
	m := v.findMountByName(mountName)
	if m == nil {
		return MountStatus{}, fmt.Errorf("%w: mount %q", ErrNoMount, mountName)
	}
	return mountStatusForEntry(m), nil
}

// GetMountConfig returns a copy of the non-secret configuration for the named mount.
// Sensitive fields (ClientSecret and RefreshToken) are redacted.
func (v *VFS) GetMountConfig(mountName string) (config.MountConfig, bool) {
	m := v.findMountByName(mountName)
	if m == nil {
		return config.MountConfig{}, false
	}
	cfg := m.cfg
	cfg.ClientSecret = ""
	cfg.RefreshToken = ""
	if cfg.Type == "onedrive" && strings.TrimSpace(cfg.Region) == "" {
		cfg.Region = "global"
	}
	if cfg.Type == "189pc" && strings.TrimSpace(cfg.CloudType) == "" {
		cfg.CloudType = "personal"
	}
	if len(m.cfg.Targets) > 0 {
		cfg.Targets = append([]string(nil), m.cfg.Targets...)
	}
	return cfg, true
}

// UpdateMountToken hot-updates an OAuth mount's refresh/access token in memory and
// persists it via TokenStore, then invalidates all VFS caches.
func (v *VFS) UpdateMountToken(ctx context.Context, mountName, refreshToken, accessToken string, expiresAt time.Time) error {
	m := v.findMountByName(mountName)
	if m == nil {
		return fmt.Errorf("%w: mount %q", ErrNoMount, mountName)
	}
	drv, ok := m.driver.(OAuthMountDriver)
	if !ok {
		return fmt.Errorf("%w: mount %q (type %s)", ErrOAuthUnsupported, m.cfg.Name, m.cfg.Type)
	}
	if err := drv.SetToken(ctx, refreshToken, accessToken, expiresAt); err != nil {
		return err
	}
	v.InvalidateAll()
	return nil
}

// ExchangeMountAuthCode exchanges an OAuth authorization code on the server using the
// mount's configured client credentials, persists the tokens, and invalidates all VFS caches.
func (v *VFS) ExchangeMountAuthCode(ctx context.Context, mountName, code, redirectURI, codeVerifier string) error {
	m := v.findMountByName(mountName)
	if m == nil {
		return fmt.Errorf("%w: mount %q", ErrNoMount, mountName)
	}
	drv, ok := m.driver.(OAuthMountDriver)
	if !ok {
		return fmt.Errorf("%w: mount %q (type %s)", ErrOAuthUnsupported, m.cfg.Name, m.cfg.Type)
	}
	if err := drv.ExchangeAuthCode(ctx, code, redirectURI, codeVerifier); err != nil {
		return err
	}
	v.InvalidateAll()
	return nil
}

// resolveMount performs longest-prefix mount matching for cleanPath.
func (v *VFS) resolveMount(cleanPath string) (*mountEntry, string) {
	v.mu.RLock()
	defer v.mu.RUnlock()

	for _, m := range v.mounts {
		if m.mountPath == "/" {
			return m, cleanPath
		}
		if cleanPath == m.mountPath {
			return m, "/"
		}
		if strings.HasPrefix(cleanPath, m.mountPath+"/") {
			return m, cleanPath[len(m.mountPath):]
		}
	}
	return nil, ""
}

// virtualChildren returns immediate virtual child directory entries strictly under cleanDir
// created by mounts rooted deeper than cleanDir.
func (v *VFS) virtualChildren(cleanDir string) []Obj {
	v.mu.RLock()
	defer v.mu.RUnlock()

	prefix := cleanDir
	if prefix != "/" {
		prefix += "/"
	}

	seen := make(map[string]struct{})
	var children []Obj
	for _, m := range v.mounts {
		if m.mountPath == cleanDir {
			continue
		}
		if !strings.HasPrefix(m.mountPath, prefix) {
			continue
		}
		rest := strings.TrimPrefix(m.mountPath, prefix)
		if rest == "" {
			continue
		}
		seg, _, _ := strings.Cut(rest, "/")
		if seg == "" {
			continue
		}
		if _, dup := seen[seg]; dup {
			continue
		}
		seen[seg] = struct{}{}
		childPath := path.Join(cleanDir, seg)
		children = append(children, Obj{
			ID:    childPath,
			Name:  seg,
			Path:  childPath,
			IsDir: true,
		})
	}
	sort.Slice(children, func(i, j int) bool {
		return children[i].Name < children[j].Name
	})
	return children
}

// List lists the directory entries at p using longest-prefix routing, virtual directories,
// per-mount TTL caching, singleflight deduplication, and QPS rate limiting.
func (v *VFS) List(ctx context.Context, p string) ([]Obj, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleanPath := CleanPath(p)
	m, relPath := v.resolveMount(cleanPath)
	virtuals := v.virtualChildren(cleanPath)

	if m == nil {
		if len(virtuals) > 0 || cleanPath == "/" {
			return virtuals, nil
		}
		return nil, ErrNotFound
	}

	objs, err := v.listMount(ctx, m, relPath)
	if err != nil {
		if len(virtuals) > 0 && IsNotFound(err) {
			return virtuals, nil
		}
		return nil, err
	}

	return mergeVirtualChildren(objs, virtuals), nil
}

func mergeVirtualChildren(objs, virtuals []Obj) []Obj {
	if len(virtuals) == 0 {
		out := make([]Obj, len(objs))
		copy(out, objs)
		return out
	}
	seen := make(map[string]struct{}, len(objs))
	out := make([]Obj, 0, len(objs)+len(virtuals))
	for _, o := range objs {
		seen[o.Name] = struct{}{}
		out = append(out, o)
	}
	for _, vc := range virtuals {
		if _, exists := seen[vc.Name]; !exists {
			out = append(out, vc)
		}
	}
	return out
}

func (v *VFS) listMount(ctx context.Context, m *mountEntry, relPath string) ([]Obj, error) {
	now := v.now()
	m.cacheMu.RLock()
	entry, ok := m.dirCache[relPath]
	m.cacheMu.RUnlock()
	if ok && now.Before(entry.expiresAt) {
		out := make([]Obj, len(entry.objs))
		copy(out, entry.objs)
		return out, nil
	}

	ch := m.dirGroup.DoChan(relPath, func() (any, error) {
		// Re-check cache in case another flight just populated it.
		now := v.now()
		m.cacheMu.RLock()
		entry, ok := m.dirCache[relPath]
		m.cacheMu.RUnlock()
		if ok && now.Before(entry.expiresAt) {
			return entry.objs, nil
		}

		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()

		if err := m.waitRate(fetchCtx); err != nil {
			return nil, err
		}
		raw, err := m.driver.List(fetchCtx, relPath)
		if err != nil {
			return nil, err
		}

		normalized := make([]Obj, len(raw))
		for i, o := range raw {
			if o.Path == "" {
				o.Path = path.Join(relPath, o.Name)
			}
			o.Path = joinVFSPath(m.mountPath, o.Path)
			normalized[i] = o
		}

		m.cacheMu.Lock()
		m.dirCache[relPath] = dirCacheEntry{
			objs:      normalized,
			expiresAt: v.now().Add(m.cacheTTL),
		}
		m.cacheMu.Unlock()

		return normalized, nil
	})

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		objs := res.Val.([]Obj)
		out := make([]Obj, len(objs))
		copy(out, objs)
		return out, nil
	}
}

// Get returns metadata for a single file or directory at p.
func (v *VFS) Get(ctx context.Context, p string) (Obj, error) {
	if err := ctx.Err(); err != nil {
		return Obj{}, err
	}
	cleanPath := CleanPath(p)
	m, relPath := v.resolveMount(cleanPath)
	if m == nil {
		if cleanPath == "/" || len(v.virtualChildren(cleanPath)) > 0 {
			name := path.Base(cleanPath)
			if cleanPath == "/" {
				name = "/"
			}
			return Obj{
				ID:    cleanPath,
				Name:  name,
				Path:  cleanPath,
				IsDir: true,
			}, nil
		}
		return Obj{}, ErrNotFound
	}

	// Fast path: check fresh parent directory cache if present.
	if relPath != "/" {
		parentRel := CleanPath(path.Dir(relPath))
		now := v.now()
		m.cacheMu.RLock()
		entry, ok := m.dirCache[parentRel]
		m.cacheMu.RUnlock()
		if ok && now.Before(entry.expiresAt) {
			for _, item := range entry.objs {
				if item.Path == cleanPath {
					return item, nil
				}
			}
		}
	}

	if err := m.waitRate(ctx); err != nil {
		return Obj{}, err
	}
	obj, err := m.driver.Get(ctx, relPath)
	if err != nil {
		if IsNotFound(err) && len(v.virtualChildren(cleanPath)) > 0 {
			return Obj{
				ID:    cleanPath,
				Name:  path.Base(cleanPath),
				Path:  cleanPath,
				IsDir: true,
			}, nil
		}
		return Obj{}, err
	}
	obj.Path = cleanPath
	if obj.Name == "" {
		obj.Name = path.Base(cleanPath)
	}
	return obj, nil
}

// Link resolves a direct/proxy streaming Link for file path p with singleflight
// deduplication and TTL caching respecting Link.ExpiresAt.
func (v *VFS) Link(ctx context.Context, p string) (*Link, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleanPath := CleanPath(p)
	m, relPath := v.resolveMount(cleanPath)
	if m == nil {
		return nil, ErrNotFound
	}

	// Alias mounts delegate directly so random load balancing and failover are never masked
	// by an extra link cache layer; underlying target mounts still cache their own links.
	if m.cfg.Type == "alias" {
		if err := m.waitRate(ctx); err != nil {
			return nil, err
		}
		link, err := m.driver.Link(ctx, Obj{Path: relPath, Name: path.Base(relPath)})
		if err != nil {
			return nil, err
		}
		if m.cfg.Proxy {
			link.MustProxy = true
		}
		return link.Clone(), nil
	}

	now := v.now()
	m.cacheMu.RLock()
	entry, ok := m.linkCache[relPath]
	m.cacheMu.RUnlock()
	if ok && now.Before(entry.expiresAt) && !entry.link.IsExpired(now) {
		return entry.link.Clone(), nil
	}

	ch := m.linkGroup.DoChan(relPath, func() (any, error) {
		now := v.now()
		m.cacheMu.RLock()
		entry, ok := m.linkCache[relPath]
		m.cacheMu.RUnlock()
		if ok && now.Before(entry.expiresAt) && !entry.link.IsExpired(now) {
			return entry.link, nil
		}

		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()

		obj, err := v.getForMount(fetchCtx, m, cleanPath, relPath)
		if err != nil {
			return nil, err
		}
		if obj.IsDir {
			return nil, ErrNotFile
		}

		driverObj := obj
		driverObj.Path = relPath

		if err := m.waitRate(fetchCtx); err != nil {
			return nil, err
		}
		link, err := m.driver.Link(fetchCtx, driverObj)
		if err != nil {
			return nil, err
		}
		if link == nil {
			return nil, fmt.Errorf("vfs: driver %q returned nil link for %s", m.cfg.Name, cleanPath)
		}

		link = link.Clone()
		if m.cfg.Proxy {
			link.MustProxy = true
		}
		if link.Size <= 0 && obj.Size > 0 {
			link.Size = obj.Size
		}
		if link.ContentType == "" && obj.MimeType != "" {
			link.ContentType = obj.MimeType
		}

		now = v.now()
		cacheExp := now.Add(m.linkTTL)
		if !link.ExpiresAt.IsZero() && link.ExpiresAt.Before(cacheExp) {
			cacheExp = link.ExpiresAt
		}
		if link.ExpiresAt.IsZero() {
			link.ExpiresAt = cacheExp
		}

		m.cacheMu.Lock()
		m.linkCache[relPath] = linkCacheEntry{
			link:      link,
			expiresAt: cacheExp,
		}
		m.cacheMu.Unlock()

		return link, nil
	})

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*Link).Clone(), nil
	}
}

func (v *VFS) getForMount(ctx context.Context, m *mountEntry, cleanPath, relPath string) (Obj, error) {
	if relPath != "/" {
		parentRel := CleanPath(path.Dir(relPath))
		now := v.now()
		m.cacheMu.RLock()
		entry, ok := m.dirCache[parentRel]
		m.cacheMu.RUnlock()
		if ok && now.Before(entry.expiresAt) {
			for _, item := range entry.objs {
				if item.Path == cleanPath {
					return item, nil
				}
			}
		}
	}
	if err := m.waitRate(ctx); err != nil {
		return Obj{}, err
	}
	obj, err := m.driver.Get(ctx, relPath)
	if err != nil {
		return Obj{}, err
	}
	obj.Path = cleanPath
	return obj, nil
}

// Walk performs a deterministic, rate-limited recursive traversal starting at rootPath.
// Returning filepath.SkipDir skips the current directory's descendants (or remaining siblings).
func (v *VFS) Walk(ctx context.Context, rootPath string, fn func(obj Obj) error) error {
	if fn == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cleanRoot := CleanPath(rootPath)
	rootObj, err := v.Get(ctx, cleanRoot)
	if err != nil {
		return err
	}
	if !rootObj.IsDir {
		err := fn(rootObj)
		if errors.Is(err, filepath.SkipDir) {
			return nil
		}
		return err
	}
	return v.walkDir(ctx, rootObj, 0, fn)
}

func (v *VFS) walkDir(ctx context.Context, dirObj Obj, depth int, fn func(obj Obj) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if depth > maxWalkDepth {
		return fmt.Errorf("vfs walk: maximum depth %d exceeded at %s", maxWalkDepth, dirObj.Path)
	}
	if err := fn(dirObj); err != nil {
		if errors.Is(err, filepath.SkipDir) {
			return nil
		}
		return err
	}

	children, err := v.List(ctx, dirObj.Path)
	if err != nil {
		return err
	}
	sort.Slice(children, func(i, j int) bool {
		return children[i].Name < children[j].Name
	})

	for _, child := range children {
		if err := ctx.Err(); err != nil {
			return err
		}
		if child.IsDir {
			if err := v.walkDir(ctx, child, depth+1, fn); err != nil {
				return err
			}
		} else {
			if err := fn(child); err != nil {
				if errors.Is(err, filepath.SkipDir) {
					return nil
				}
				return err
			}
		}
	}
	return nil
}

// InvalidateDir evicts cached directory listings and links for path p.
func (v *VFS) InvalidateDir(p string) {
	cleanPath := CleanPath(p)
	m, relPath := v.resolveMount(cleanPath)

	if m != nil {
		m.cacheMu.Lock()
		delete(m.dirCache, relPath)
		for k := range m.linkCache {
			if k == relPath || CleanPath(path.Dir(k)) == relPath {
				delete(m.linkCache, k)
			}
		}
		m.cacheMu.Unlock()
	}

	// Also clear cached listings on alias mounts since they may project this directory.
	v.mu.RLock()
	defer v.mu.RUnlock()
	for _, entry := range v.mounts {
		if entry.cfg.Type == "alias" {
			entry.cacheMu.Lock()
			clear(entry.dirCache)
			entry.cacheMu.Unlock()
		}
	}
}

// ClearMountCache validates that mountName exists and clears cached directory
// listings and streaming links for that mount (as well as driver-internal path
// caches and any alias mounts that may project it). Returns ErrNotFound if the
// mount does not exist.
func (v *VFS) ClearMountCache(mountName string) error {
	m := v.findMountByName(mountName)
	if m == nil {
		return fmt.Errorf("%w: mount %q", ErrNotFound, mountName)
	}

	m.cacheMu.Lock()
	clear(m.dirCache)
	clear(m.linkCache)
	m.cacheMu.Unlock()

	switch drv := m.driver.(type) {
	case *Cloud189Driver:
		drv.objMu.Lock()
		clear(drv.objCache)
		drv.objMu.Unlock()
	case *GDriveDriver:
		drv.idMu.Lock()
		clear(drv.idCache)
		drv.idMu.Unlock()
	}

	// Also clear cached listings on alias mounts since they may project this mount.
	v.mu.RLock()
	defer v.mu.RUnlock()
	for _, entry := range v.mounts {
		if entry != m && entry.cfg.Type == "alias" {
			entry.cacheMu.Lock()
			clear(entry.dirCache)
			clear(entry.linkCache)
			entry.cacheMu.Unlock()
		}
	}
	return nil
}

// InvalidateAll clears all directory and link caches across every mount.
func (v *VFS) InvalidateAll() {
	v.mu.RLock()
	defer v.mu.RUnlock()
	for _, m := range v.mounts {
		m.cacheMu.Lock()
		clear(m.dirCache)
		clear(m.linkCache)
		m.cacheMu.Unlock()
	}
}
