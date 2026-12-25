package hosted

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/experimental"
)

// wazeroModule is the module path the agent imports wazero under.
const wazeroModule = "github.com/tetratelabs/wazero"

// wasmCodegenTag names the runtime settings that change generated code
// (newWasmRuntime: close on context done, no debug info). wazero's
// compilation cache keys only on the module and CPU features, so code
// compiled under other settings must not share a cache folder. Change the
// tag whenever those settings change.
const wasmCodegenTag = "terminate+nodebug.1"

// wasmCacheKey identifies the compiler that produced cached machine code:
// the wazero module actually linked into this binary (the replacement when
// go.mod replaces it), its checksum, the platform and wasmCodegenTag.
// wazero stamps cache files with the version of the require line even when
// a replace points elsewhere, so a fork update alone would reuse stale code.
// The key is "" when the build has no usable version (a directory replace,
// a development build of wazero itself): then nothing is cached on disk.
func wasmCacheKey() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	return wasmCacheKeyFor(info)
}

func wasmCacheKeyFor(info *debug.BuildInfo) string {
	for _, dep := range info.Deps {
		if dep.Path != wazeroModule {
			continue
		}
		mod := dep
		if dep.Replace != nil {
			mod = dep.Replace
		}
		if mod.Version == "" || mod.Version == "(devel)" || mod.Sum == "" {
			return ""
		}
		sum := sha256.Sum256([]byte(strings.Join([]string{mod.Path, mod.Version, mod.Sum,
			runtime.GOOS, runtime.GOARCH, runtime.Version(), wasmCodegenTag}, "\n")))
		return hex.EncodeToString(sum[:12])
	}
	return ""
}

// prepareWasmCacheDir returns <root>/<key> for the current compiler
// (wasmCacheKey) and removes caches left by other compiler versions. It
// returns "" when this build cannot cache on disk or the folder cannot be
// created.
func prepareWasmCacheDir(root, key string, logf func(string, ...any)) string {
	if root == "" || key == "" {
		return ""
	}
	if entries, err := os.ReadDir(root); err == nil {
		for _, entry := range entries {
			if entry.Name() != key {
				_ = os.RemoveAll(filepath.Join(root, entry.Name()))
			}
		}
	}
	dir := filepath.Join(root, key)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		if logf != nil {
			logf("hosted: compiled-code cache disabled: %v", err)
		}
		return ""
	}
	return dir
}

// newCompilationCache returns a cache that keeps compiled code in memory
// and, when dir is set, on disk so later starts skip compilation.
func newCompilationCache(dir string, logf func(string, ...any)) wazero.CompilationCache {
	if dir != "" {
		cache, err := wazero.NewCompilationCacheWithDir(dir)
		if err == nil {
			return cache
		}
		if logf != nil {
			logf("hosted: compiled-code cache disabled: %v", err)
		}
	}
	return wazero.NewCompilationCache()
}

// maxCompileWorkers bounds the goroutines compiling one module, so a
// server start does not take every core from the servers already running.
const maxCompileWorkers = 8

// withCompileWorkers lets wazero compile a module's functions in parallel.
func withCompileWorkers(ctx context.Context) context.Context {
	return experimental.WithCompilationWorkers(ctx, min(runtime.GOMAXPROCS(0), maxCompileWorkers))
}
