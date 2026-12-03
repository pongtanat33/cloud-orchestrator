package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
)

// LoadDotEnv sets environment variables from the file at path, if it exists.
// Variables that are already set win, so a deployment's settings cannot be
// changed by a stray file. It returns the names of those whose value in the
// file is different, because an old value left in a shell is easy to miss.
// Errors never include values.
func LoadDotEnv(path string) (ignored []string, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		if name = strings.TrimSpace(name); !ok || name == "" {
			return nil, fmt.Errorf("%s line %d is not NAME=value", path, i+1)
		}
		values[name] = unquote(strings.TrimSpace(value)) // the last one wins
	}
	for name, value := range values {
		if current, set := os.LookupEnv(name); set {
			if current != value {
				ignored = append(ignored, name)
			}
			continue
		}
		if err := os.Setenv(name, value); err != nil {
			return nil, fmt.Errorf("%s: set %s: %w", path, name, err)
		}
	}
	slices.Sort(ignored)
	return ignored, nil
}

// unquote removes surrounding quotes, or a trailing " # comment" if there are
// none.
func unquote(v string) string {
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		return v[1 : len(v)-1]
	}
	if strings.HasPrefix(v, "#") {
		return ""
	}
	if i := strings.Index(v, " #"); i >= 0 {
		v = strings.TrimSpace(v[:i])
	}
	return v
}
