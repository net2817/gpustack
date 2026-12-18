package evalseed

import "os"

func jsonRead(path string) ([]byte, error) { return os.ReadFile(path) }
