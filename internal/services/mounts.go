package services

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/platform"
)

// checkData refuses what lets a service write in data that does not go away with
// the job: that of the user, or what the next job would find. It also refuses a
// container with a fixed name, which two jobs cannot both have. dir is the
// project and file its services file, where the mistake is.
func checkData(out []byte, dir, file string) error {
	var cfg struct {
		Services map[string]struct {
			ContainerName string   `json:"container_name"`
			VolumesFrom   []string `json:"volumes_from"`
			Volumes       []struct {
				Type     string `json:"type"`
				Source   string `json:"source"`
				Target   string `json:"target"`
				ReadOnly bool   `json:"read_only"`
			} `json:"volumes"`
		} `json:"services"`
		Volumes map[string]struct {
			DriverOpts map[string]any `json:"driver_opts"`
		} `json:"volumes"`
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Services)) {
		s := cfg.Services[name]
		if s.ContainerName != "" {
			return refuse("%s: service %s has container_name: %s, which only one container can have: remove it",
				place(file, "", "services", name, "container_name"), name, s.ContainerName)
		}
		for _, from := range s.VolumesFrom {
			if strings.HasPrefix(from, "container:") {
				return refuse("%s: service %s takes the volumes of %s, which is not of the job: use a named volume",
					place(file, "", "services", name, "volumes_from"), name, from)
			}
		}
		for _, v := range s.Volumes {
			if v.Type != "bind" {
				continue
			}
			at := place(file, v.Target, "services", name, "volumes")
			if !v.ReadOnly {
				return refuse("%s: service %s can write in %s, which does not go away with the job: use a named volume, or add :ro to a folder of the project that it only reads",
					at, name, v.Source)
			}
			// Docker would make a missing source, as another user on Linux.
			switch in, err := platform.Inside(dir, v.Source); {
			case err != nil:
				return refuse("%s: service %s mounts %s, which does not exist: fix the path, or use a named volume", at, name, v.Source)
			case !in:
				return refuse("%s: service %s mounts %s, which is outside the project: copy it into the project, or use a named volume", at, name, v.Source)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Volumes)) {
		if len(cfg.Volumes[name].DriverOpts) > 0 {
			return refuse("%s: volume %s has driver_opts, which can lead to data that is not of the job: remove them",
				place(file, "", "volumes", name, "driver_opts"), name)
		}
	}
	return nil
}

// place tells where in the services file the key is that keys lead to: a section,
// one of its names, and what that one has. With a target it is the mount at that
// path of the container. Without the last key it is the name, and there is no line
// if the name comes from another file.
func place(file, target string, keys ...string) string {
	var doc yaml.Node
	b, err := os.ReadFile(file) //nolint:gosec // G304: the services file of the project
	if err != nil || yaml.Unmarshal(b, &doc) != nil || len(doc.Content) == 0 {
		return config.ServicesFile
	}
	at := doc.Content[0]
	line := 0
	for i, name := range keys {
		key, value := entry(at, name)
		if key == nil && i < 2 {
			return config.ServicesFile
		}
		if key == nil {
			target = ""
			break
		}
		line, at = key.Line, value
	}
	for _, mount := range at.Content {
		if target != "" && mountsAt(mount, target) {
			line = mount.Line
		}
	}
	return fmt.Sprintf("%s, line %d", config.ServicesFile, line)
}

// entry finds a key of a mapping, with its value.
func entry(n *yaml.Node, name string) (key, value *yaml.Node) {
	if n.Kind != yaml.MappingNode {
		return nil, nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == name {
			value = n.Content[i+1]
			if value.Kind == yaml.AliasNode {
				value = value.Alias
			}
			return n.Content[i], value
		}
	}
	return nil, nil
}

// mountsAt reports whether an item of volumes, in either syntax, is the one at
// target.
func mountsAt(mount *yaml.Node, target string) bool {
	if _, value := entry(mount, "target"); value != nil {
		return path.Clean(value.Value) == target
	}
	return slices.ContainsFunc(strings.Split(mount.Value, ":"), func(part string) bool { return path.Clean(part) == target })
}
