package stencil

import (
	"bytes"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"path"
	"sync"
)

// Config holds all configuration for a Temper engine instance.
//
// Views, Layouts, and Partials are fs.FS values rooted at each template
// directory. For development pass os.DirFS("views") (reads from disk on every
// render). For production embed the directories with //go:embed and pass the
// embedded sub-filesystems — no disk I/O, templates live in the binary.
type Config struct {
	Views         fs.FS            // Filesystem rooted at the page-templates directory
	Layouts       fs.FS            // Filesystem rooted at the layouts directory
	Partials      fs.FS            // Filesystem rooted at the partials directory
	DefaultLayout string           // Name of the default layout (without extension)
	Extension     string           // Template file extension (e.g., ".html")
	Funcs         template.FuncMap // Custom user-defined template functions
	DisableCache  bool             // Disable partial template caching; templates are re-parsed on every render
}

// Engine is the Temper template rendering engine.
// It is safe for concurrent use after construction.
type Engine struct {
	config       Config
	partialCache sync.Map // key: partial name, value: *template.Template
}

// New creates a new Engine with the given config.
// If Extension is empty it defaults to ".html".
func New(config Config) *Engine {
	if config.Extension == "" {
		config.Extension = ".html"
	}
	return &Engine{config: config}
}

// Reload clears the partial template cache. Call this during development
// when partial files change on disk and you want to pick up the new versions
// without restarting the process.
func (e *Engine) Reload() {
	e.partialCache.Range(func(k, _ any) bool {
		e.partialCache.Delete(k)
		return true
	})
}

// =====================================================================
// Rendering
// =====================================================================

// Option is a functional option for the Render method.
type Option func(*renderOpts)

type renderOpts struct {
	layout   string
	noLayout bool
}

func applyOptions(defaultLayout string, opts []Option) *renderOpts {
	ro := &renderOpts{layout: defaultLayout}
	for _, opt := range opts {
		opt(ro)
	}
	return ro
}

// WithLayout overrides the default layout for a single Render call.
func WithLayout(name string) Option {
	return func(ro *renderOpts) {
		ro.layout = name
		ro.noLayout = false
	}
}

// WithoutLayout renders the page template without any layout wrapper.
// Useful for HTMX partials or AJAX responses.
func WithoutLayout() Option {
	return func(ro *renderOpts) {
		ro.noLayout = true
	}
}

// Render executes the named page template and writes the output to w.
// By default the page is wrapped in the DefaultLayout. Use WithLayout or
// WithoutLayout to override the layout per call.
func (e *Engine) Render(w io.Writer, name string, data any, opts ...Option) error {
	ro := applyOptions(e.config.DefaultLayout, opts)

	pageFile := name + e.config.Extension
	if err := validateFSPath(pageFile); err != nil {
		return fmt.Errorf("page %q: %w", name, err)
	}
	pageName := path.Base(pageFile)

	if ro.noLayout {
		t, err := template.New(pageName).Funcs(e.buildFuncMap(nil)).ParseFS(e.config.Views, pageFile)
		if err != nil {
			return fmt.Errorf("parse page %q: %w", name, err)
		}
		return t.Execute(w, data)
	}

	layoutFile := ro.layout + e.config.Extension
	if err := validateFSPath(layoutFile); err != nil {
		return fmt.Errorf("layout %q: %w", ro.layout, err)
	}
	layoutName := path.Base(layoutFile)

	// yield closes over t (the variable, not the value). By the time yield is
	// called — inside t.Execute below — t has been fully parsed and assigned.
	var t *template.Template
	yield := func() (template.HTML, error) {
		var buf bytes.Buffer
		if err := t.ExecuteTemplate(&buf, pageName, data); err != nil {
			return "", fmt.Errorf("execute page %q: %w", name, err)
		}
		return template.HTML(buf.Bytes()), nil
	}

	var err error
	t, err = template.New(layoutName).Funcs(e.buildFuncMap(yield)).ParseFS(e.config.Layouts, layoutFile)
	if err != nil {
		return fmt.Errorf("parse layout %q: %w", ro.layout, err)
	}
	t, err = t.ParseFS(e.config.Views, pageFile)
	if err != nil {
		return fmt.Errorf("parse page %q: %w", name, err)
	}

	return t.Execute(w, data)
}

// buildFuncMap returns the FuncMap for a layout+page render.
// Pass nil for yield when rendering without a layout.
func (e *Engine) buildFuncMap(yield func() (template.HTML, error)) template.FuncMap {
	fm := template.FuncMap{
		"yield": func() (template.HTML, error) {
			if yield == nil {
				return "", fmt.Errorf("yield called without a layout context")
			}
			return yield()
		},
		"partial": func(name string, data ...any) (template.HTML, error) {
			var d any
			if len(data) > 0 {
				d = data[0]
			}
			return e.renderPartial(name, d)
		},
	}

	for k, v := range e.config.Funcs {
		fm[k] = v
	}

	return fm
}

// partialFuncMap returns a static FuncMap used when parsing and executing
// partial templates. Partials are never layout templates, so yield is not
// meaningful here — calling it is a template authoring mistake.
func (e *Engine) partialFuncMap() template.FuncMap {
	fm := template.FuncMap{
		"yield": func() (template.HTML, error) {
			return "", fmt.Errorf("yield is not available inside partials")
		},
		"partial": func(name string, data ...any) (template.HTML, error) {
			var d any
			if len(data) > 0 {
				d = data[0]
			}
			return e.renderPartial(name, d)
		},
	}

	for k, v := range e.config.Funcs {
		fm[k] = v
	}

	return fm
}

// renderPartial executes a partial template, using the partial cache.
// On first use the template is parsed and stored; subsequent calls reuse the
// cached *template.Template. The cache is safe for concurrent use.
func (e *Engine) renderPartial(name string, data any) (template.HTML, error) {
	compFile := name + e.config.Extension
	if err := validateFSPath(compFile); err != nil {
		return "", fmt.Errorf("partial %q: %w", name, err)
	}

	t, err := e.loadPartial(name, compFile)
	if err != nil {
		return "", err
	}

	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("execute partial %q: %w", name, err)
	}

	return template.HTML(buf.Bytes()), nil
}

// loadPartial returns the template for name. When caching is enabled the
// template is parsed on first use and stored; subsequent calls reuse the cached
// value. When DisableCache is true the template is always re-parsed from the FS.
func (e *Engine) loadPartial(name, compFile string) (*template.Template, error) {
	if !e.config.DisableCache {
		if cached, ok := e.partialCache.Load(name); ok {
			return cached.(*template.Template), nil
		}
	}

	compName := path.Base(compFile)
	t, err := template.New(compName).Funcs(e.partialFuncMap()).ParseFS(e.config.Partials, compFile)
	if err != nil {
		return nil, fmt.Errorf("parse partial %q: %w", name, err)
	}

	if e.config.DisableCache {
		return t, nil
	}

	// LoadOrStore is safe under concurrency: if another goroutine stored first
	// we discard our parse result and use theirs — both are equivalent.
	actual, _ := e.partialCache.LoadOrStore(name, t)
	return actual.(*template.Template), nil
}

// validateFSPath returns an error if p is not a valid io/fs path.
// This prevents directory traversal attacks without requiring a real filesystem call.
func validateFSPath(p string) error {
	if !fs.ValidPath(p) {
		return fmt.Errorf("invalid path %q", p)
	}
	return nil
}
