package skills

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
)

var (
	ErrMissing   = errors.New("技能不存在或不可用")
	ErrAmbiguous = errors.New("技能重名，请指定来源")
	ErrDuplicate = errors.New("重复的技能限定名")
)

// Source scope comes from trusted assembly, never from the manifest.
type Source struct {
	scope     string
	files     fs.FS
	dir       string
	workspace bool
}

func Embedded(files fs.FS) Source { return Source{scope: "system", files: files} }

func Directory(scope, dir string) Source { return Source{scope: scope, dir: dir} }

func Workspace(dir string) Source { return Source{scope: "workspace", dir: dir, workspace: true} }

type Entry struct {
	Manifest
	ID, Digest, Body string
	resources        map[string][]byte
}

func (e Entry) copy() Entry {
	e.Triggers = slices.Clone(e.Triggers)
	e.Requires.Skills = slices.Clone(e.Requires.Skills)
	e.Requires.Tools = slices.Clone(e.Requires.Tools)
	e.Resources = slices.Clone(e.Resources)
	e.Output.Formats = slices.Clone(e.Output.Formats)
	return e
}

func (e Entry) Resource(id string) ([]byte, error) {
	data, ok := e.resources[id]
	if !ok {
		return nil, ErrMissing
	}
	return slices.Clone(data), nil
}

type Registry struct {
	entries map[string]Entry
	ids     []string
}

// Build snapshots bytes, not open handles. Malformed packages produce local
// diagnostics; source failures and duplicate qualified names fail assembly.
func Build(sources ...Source) (*Registry, []error, error) {
	r := &Registry{entries: map[string]Entry{}}
	var issues []error
	for _, src := range sources {
		if err := r.addSource(src, &issues); err != nil {
			return nil, issues, err
		}
	}
	slices.Sort(r.ids)
	return r, issues, nil
}

func (r *Registry) addSource(src Source, issues *[]error) error {
	if !validScope(src.scope) {
		return ErrManifest
	}
	files := src.files
	if files == nil {
		root, err := os.OpenRoot(src.dir)
		if err != nil {
			return err
		}
		defer root.Close()
		if src.workspace {
			sub, err := root.OpenRoot(".claw/skills")
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			defer sub.Close()
			files = sub.FS()
		} else {
			files = root.FS()
		}
	}
	dirs, err := fs.ReadDir(files, ".")
	if err != nil {
		return err
	}
	for _, dir := range dirs {
		if !dir.IsDir() || strings.HasPrefix(dir.Name(), ".") {
			continue
		}
		id := src.scope + ":" + dir.Name()
		if _, exists := r.entries[id]; exists {
			return fmt.Errorf("%w: %s", ErrDuplicate, id)
		}
		e, err := readEntry(files, dir.Name())
		if err != nil {
			*issues = append(*issues, fmt.Errorf("%s: %w", id, err))
			continue
		}
		e.ID = id
		r.entries[id] = e
		r.ids = append(r.ids, id)
	}
	return nil
}

func readBounded(files fs.FS, name string, limit int) ([]byte, error) {
	// A package cannot import files from a sibling via a link.
	for part := name; part != "."; part = path.Dir(part) {
		info, err := fs.Lstat(files, part)
		if err != nil {
			return nil, err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return nil, ErrManifest
		}
	}
	info, err := fs.Stat(files, name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > int64(limit) {
		return nil, ErrManifest
	}
	f, err := files.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, ErrManifest
	}
	return data, nil
}

func readEntry(files fs.FS, dir string) (Entry, error) {
	raw, err := readBounded(files, path.Join(dir, "SKILL.md"), MaxBody+maxHeader)
	if err != nil {
		return Entry{}, err
	}
	m, body, err := Parse(dir, raw)
	if err != nil {
		return Entry{}, err
	}
	e := Entry{Manifest: m, Body: body, resources: map[string][]byte{}}
	h := sha256.New()
	fmt.Fprintf(h, "%x", sha256.Sum256(raw))
	size := len(raw)
	for _, res := range m.Resources {
		b, err := readBounded(files, path.Join(dir, res.Path), min(maxResource, maxBundle-size))
		if err != nil {
			return Entry{}, err
		}
		e.resources[res.ID] = b
		size += len(b)
		fmt.Fprintf(h, "%x", sha256.Sum256(b))
	}
	e.Digest = fmt.Sprintf("%x", h.Sum(nil))
	return e, nil
}

// View filters before listing, matching or resolving short names. A caller can
// only narrow this view. The platform owns live grant checks separately.
func (r *Registry) View(allow func(string) bool) *Registry {
	v := &Registry{entries: map[string]Entry{}}
	for _, id := range r.ids {
		if allow != nil && allow(id) {
			v.entries[id] = r.entries[id]
			v.ids = append(v.ids, id)
		}
	}
	return v
}

func (r *Registry) IDs() []string { return slices.Clone(r.ids) }

func (r *Registry) Lookup(name string) (Entry, error) {
	if !ValidID(name) {
		return Entry{}, ErrManifest
	}
	if strings.Contains(name, ":") {
		e, ok := r.entries[name]
		if !ok {
			return Entry{}, ErrMissing
		}
		return e.copy(), nil
	}
	var match Entry
	for _, id := range r.ids {
		e := r.entries[id]
		if e.Name != name {
			continue
		}
		if match.ID != "" {
			return Entry{}, ErrAmbiguous
		}
		match = e
	}
	if match.ID == "" {
		return Entry{}, ErrMissing
	}
	return match.copy(), nil
}
