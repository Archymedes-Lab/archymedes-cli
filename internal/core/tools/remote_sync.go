package tools

import (
	"context"
	"io/fs"
	"os"
	"path"
	"path/filepath"
)

// UploadMax is the most files one upload copies into a sandbox. It seeds a workspace; it is not a
// sync engine, and a silent upload of a repository's build output would be a worse surprise than
// a stated limit.
const UploadMax = 300

// Upload copies the local project's text files into the sandbox, skipping dependency and build
// directories, binaries and oversized files, and everything past UploadMax.
func (r *Remote) Upload(ctx context.Context, localRoot string) (uploaded, skipped []string, err error) {
	walkErr := filepath.WalkDir(localRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			if p != localRoot && skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		relOS, _ := filepath.Rel(localRoot, p)
		rel := filepath.ToSlash(relOS)
		if len(uploaded) >= UploadMax {
			skipped = append(skipped, rel)
			return nil
		}
		data, err := readText(p)
		if err != nil {
			skipped = append(skipped, rel)
			return nil
		}
		if err := r.Box.WriteFile(ctx, r.ID, path.Join(r.Root, rel), data); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			skipped = append(skipped, rel)
			return nil
		}
		r.remember(rel, data)
		uploaded = append(uploaded, rel)
		return nil
	})
	return uploaded, skipped, walkErr
}

// Download copies the sandbox's project files into a local directory, so work done remotely can
// be kept after the sandbox is gone. It writes only inside localRoot.
func (r *Remote) Download(ctx context.Context, localRoot string) (written, failed []string, err error) {
	files, err := r.files(ctx, r.Root)
	if err != nil {
		return nil, nil, err
	}
	into := NewWorkspace(localRoot)
	for _, rel := range files {
		if ctx.Err() != nil {
			return written, failed, ctx.Err()
		}
		abs, _, err := into.resolve(rel)
		if err != nil {
			failed = append(failed, rel)
			continue
		}
		data, err := r.read(ctx, path.Join(r.Root, rel))
		if err != nil {
			failed = append(failed, rel)
			continue
		}
		if os.MkdirAll(filepath.Dir(abs), 0o755) != nil || os.WriteFile(abs, data, 0o644) != nil {
			failed = append(failed, rel)
			continue
		}
		written = append(written, rel)
	}
	return written, failed, nil
}
