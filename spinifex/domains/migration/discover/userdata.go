package discover

import (
	"encoding/json"
	"regexp"
	"slices"
	"sort"
	"strings"
)

var (
	heredocStart = regexp.MustCompile(`^\s*cat\s+>\s*(\S+)\s*<<-?\s*['"]?([A-Za-z_][A-Za-z0-9_]*)['"]?\s*$`)
	unitVerb     = regexp.MustCompile(`systemctl\s+(?:--now\s+)?(?:enable|restart|start)\s+(?:--now\s+|--no-block\s+)*([A-Za-z0-9@._-]+\.service)`)
)

// ReadUserDataHints finds the JSON files a shell user data writes with a
// here-document, and the units it starts. It keeps key names only.
func ReadUserDataHints(raw []byte) UserDataHints {
	h := UserDataHints{Present: len(raw) > 0}
	lines := strings.Split(string(raw), "\n")
	for i := 0; i < len(lines); i++ {
		m := heredocStart.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		path, end := m[1], m[2]
		var body []string
		j := i + 1
		for ; j < len(lines) && strings.TrimSpace(lines[j]) != end; j++ {
			body = append(body, lines[j])
		}
		i = j
		if !strings.HasSuffix(path, ".json") {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(strings.Join(body, "\n")), &obj) != nil {
			continue
		}
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		h.ConfigFiles = append(h.ConfigFiles, ConfigFile{Path: path, Keys: keys})
	}
	for _, line := range lines {
		if strings.Contains(line, "disable") {
			continue
		}
		for _, m := range unitVerb.FindAllStringSubmatch(line, -1) {
			if !slices.Contains(h.Units, m[1]) {
				h.Units = append(h.Units, m[1])
			}
		}
	}
	return h
}
