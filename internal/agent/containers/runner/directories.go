package runner

import (
	"errors"
	"fmt"
	"io/fs"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// checkDirectories says why the directories of a container cannot be mounted. Docker follows links, and one could lead out of
// the project's own directory: each part of a source, /srv too, has to be a real directory. The sources are in shortest form.
func checkDirectories(lstat func(string) (fs.FileInfo, error), all []control.Directory) error {
	for _, d := range all {
		if err := checkDirectory(lstat, d); err != nil {
			return err
		}
	}
	return nil
}

func checkDirectory(lstat func(string) (fs.FileInfo, error), d control.Directory) error {
	for end := 1; end <= len(d.Source); end++ {
		if end < len(d.Source) && d.Source[end] != '/' {
			continue
		}
		part := d.Source[:end]
		info, err := lstat(part)
		switch {
		case errors.Is(err, fs.ErrNotExist) && d.Create:
			return nil // nor is there anything below it
		case errors.Is(err, fs.ErrNotExist):
			return fmt.Errorf("the directory %s is missing on this node", d.Source)
		case err != nil:
			return fmt.Errorf("the directory %s cannot be looked at: %w", d.Source, err)
		case info.Mode()&fs.ModeSymlink != 0 && part == d.Source:
			return fmt.Errorf("the directory %s is a symlink", d.Source)
		case info.Mode()&fs.ModeSymlink != 0:
			return fmt.Errorf("the directory %s leads through the symlink %s", d.Source, part)
		case !info.IsDir() && part == d.Source:
			return fmt.Errorf("%s is no directory", d.Source)
		case !info.IsDir():
			return fmt.Errorf("the directory %s leads through %s, which is no directory", d.Source, part)
		}
	}
	return nil
}
