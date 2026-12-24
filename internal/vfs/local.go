package vfs

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/qbisi/finlist/internal/config"
)

// LocalDriver is a strictly read-only local directory driver for development and testing.
type LocalDriver struct {
	name    string
	rootDir string
}

// NewLocalDriver initializes a strictly read-only local directory driver.
func NewLocalDriver(cfg config.MountConfig) (*LocalDriver, error) {
	if strings.TrimSpace(cfg.RootDir) == "" {
		return nil, fmt.Errorf("local driver %q: root_dir is required", cfg.Name)
	}
	absRoot, err := filepath.Abs(cfg.RootDir)
	if err != nil {
		return nil, fmt.Errorf("local driver %q: resolve root_dir: %w", cfg.Name, err)
	}
	return &LocalDriver{
		name:    cfg.Name,
		rootDir: absRoot,
	}, nil
}

func (d *LocalDriver) Name() string { return d.name }
func (d *LocalDriver) Type() string { return "local" }

func (d *LocalDriver) resolve(relPath string) (cleanRel string, fullPath string, err error) {
	cleanRel = CleanPath(relPath)
	trimmed := strings.TrimPrefix(cleanRel, "/")
	fullPath = filepath.Join(d.rootDir, filepath.FromSlash(trimmed))

	rel, err := filepath.Rel(d.rootDir, fullPath)
	if err != nil {
		return "", "", ErrInvalidPath
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", ErrInvalidPath
	}
	return cleanRel, fullPath, nil
}

func (d *LocalDriver) List(ctx context.Context, relPath string) ([]Obj, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleanRel, fullPath, err := d.resolve(relPath)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if !info.IsDir() {
		return nil, ErrNotDir
	}

	entries, err := os.ReadDir(fullPath)
	if err != nil {
		return nil, err
	}

	objs := make([]Obj, 0, len(entries))
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fi, err := entry.Info()
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		childRel := path.Join(cleanRel, entry.Name())
		objs = append(objs, fileInfoToObj(childRel, fi))
	}
	return objs, nil
}

func (d *LocalDriver) Get(ctx context.Context, relPath string) (Obj, error) {
	if err := ctx.Err(); err != nil {
		return Obj{}, err
	}
	cleanRel, fullPath, err := d.resolve(relPath)
	if err != nil {
		return Obj{}, err
	}
	fi, err := os.Stat(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			return Obj{}, ErrNotFound
		}
		return Obj{}, err
	}
	obj := fileInfoToObj(cleanRel, fi)
	if cleanRel == "/" {
		obj.Name = "/"
	}
	return obj, nil
}

func (d *LocalDriver) Link(ctx context.Context, obj Obj) (*Link, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	_, fullPath, err := d.resolve(obj.Path)
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if fi.IsDir() {
		return nil, ErrNotFile
	}
	return &Link{
		LocalPath:   fullPath,
		MustProxy:   true,
		Size:        fi.Size(),
		ContentType: ContentTypeByExt(fi.Name()),
	}, nil
}

func fileInfoToObj(relPath string, fi os.FileInfo) Obj {
	modTime := fi.ModTime().UTC()
	obj := Obj{
		ID:      relPath,
		Name:    fi.Name(),
		Path:    relPath,
		ModTime: modTime,
		IsDir:   fi.IsDir(),
	}
	if !fi.IsDir() {
		obj.Size = fi.Size()
		obj.ETag = fmt.Sprintf("%x-%x", modTime.UnixNano(), fi.Size())
		obj.MimeType = ContentTypeByExt(fi.Name())
	}
	return obj
}
