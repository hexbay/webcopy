package clone

import (
	"io/fs"
	"os"
	"path/filepath"
)

type fileMutator func(path string, data []byte) (newData []byte, ok bool)

func walkFiles(root string, mut fileMutator) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		nd, ok := mut(p, data)
		if !ok {
			return nil
		}
		return writeFileAtomic(p, nd, 0o644)
	})
}
