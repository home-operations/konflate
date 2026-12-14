package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/home-operations/flate/pkg/manifest"
	"github.com/home-operations/flate/pkg/orchestrator"
)

// loadSupply reads the operator's supply paths (see config.Supply) into the
// documents flate takes as reference-only inputs. A path is a YAML file or a
// directory, of which the *.yaml and *.yml files directly inside are read in
// name order. Every document must be a Kubernetes object flate accepts, so a
// broken file fails here, at startup, rather than as an error on every render.
// Errors name the file and document but never quote its content, which may be
// a credential. ctx is checked before each file, the reads themselves being
// uninterruptible.
func loadSupply(ctx context.Context, paths []string) ([]orchestrator.SuppliedDocument, error) {
	var out []orchestrator.SuppliedDocument
	for _, path := range paths {
		files, err := supplyFiles(ctx, path)
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			docs, err := loadSupplyFile(ctx, file)
			if err != nil {
				return nil, err
			}
			out = append(out, docs...)
		}
	}
	return out, nil
}

// supplyFiles expands one supply path into the files to read. Entries are
// stat'ed through symlinks because a mounted ConfigMap or Secret exposes each
// key as a symlink, next to dot-prefixed bookkeeping directories that the
// extension filter leaves out.
func supplyFiles(ctx context.Context, path string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("engine: supply: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("engine: supply: %w", err)
	}
	if !info.IsDir() {
		return []string{path}, nil
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, fmt.Errorf("engine: supply: %w", err)
	}
	var files []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !slices.Contains([]string{".yaml", ".yml"}, filepath.Ext(name)) {
			continue
		}
		file := filepath.Join(path, name)
		info, err := os.Stat(file)
		if err != nil {
			return nil, fmt.Errorf("engine: supply: %w", err)
		}
		if !info.IsDir() {
			files = append(files, file)
		}
	}
	return files, nil
}

func loadSupplyFile(ctx context.Context, file string) (_ []orchestrator.SuppliedDocument, err error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("engine: supply: %w", err)
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, fmt.Errorf("engine: supply: %w", err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("engine: supply: %w", closeErr))
		}
	}()
	docs, err := manifest.DecodeDocs(f, manifest.RequiredDocuments)
	if err == nil {
		err = manifest.DocumentFailure(docs)
	}
	if err != nil {
		return nil, fmt.Errorf("engine: supply %q: %w", file, err)
	}
	out := make([]orchestrator.SuppliedDocument, 0, len(docs))
	for _, doc := range docs {
		// Parsed on a copy: ParseDoc sanitizes the document it is given, and
		// flate does that itself on the original.
		parsed, err := manifest.ParseDoc(manifest.DeepCopyMap(doc.Document), manifest.ParseDocOptions{RequiredIdentity: true})
		if err != nil {
			return nil, fmt.Errorf("engine: supply %q document %d: %w", file, doc.Ordinal+1, err)
		}
		// ParseDoc passes a document it doesn't model as an object (a
		// Kustomize build file) without an error; flate rejects it per render.
		if parsed.Object == nil {
			return nil, fmt.Errorf("engine: supply %q document %d: not a Kubernetes object", file, doc.Ordinal+1)
		}
		out = append(out, orchestrator.SuppliedDocument{Doc: doc.Document, InputPath: file, Ordinal: doc.Ordinal})
	}
	return out, nil
}
