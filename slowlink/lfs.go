package slowlink

import (
	"io/fs"
	"path/filepath"
	"regexp"
)

var lfsID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// pushLFS uploads the fetched large files by id. "git lfs push --all" walks
// every ref again first, which can spin for a long time on a large repository.
// The host skips the objects it already has.
func (r *run) pushLFS() error {
	var ids []string
	err := filepath.WalkDir(filepath.Join(r.dir, "lfs", "objects"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == filepath.Join(r.dir, "lfs", "objects") {
				return filepath.SkipAll // no large files
			}
			return err
		}
		if !d.IsDir() && lfsID.MatchString(d.Name()) {
			ids = append(ids, d.Name())
		}
		return nil
	})
	if err != nil {
		return err
	}
	for len(ids) > 0 {
		n := min(len(ids), 100) // keep the command line short
		args := append([]string{"lfs", "push", "--object-id", "destination"}, ids[:n]...)
		if _, err := r.git(r.o.Destination.Auth, true, args...); err != nil {
			return err
		}
		ids = ids[n:]
	}
	return nil
}
