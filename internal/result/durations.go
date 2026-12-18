package result

import (
	"encoding/json"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

// maxSamples bounds the passing durations kept per gate; the newest win.
const maxSamples = 20

// MaxSamples exposes the retention bound so timeout sizing can be checked.
const MaxSamples = maxSamples

const durationsExt = ".durations.json"

// LoadDurations returns each gate's recent passing durations in milliseconds,
// oldest first. Missing or unreadable history is empty: it only tunes a limit.
func LoadDurations(e env.Env, root string) map[string][]int64 {
	path, err := SiblingPath(e, root, durationsExt)
	if err != nil {
		return nil
	}
	data, err := readFile(path)
	if err != nil {
		return nil
	}
	var got map[string][]int64
	if json.Unmarshal(data, &got) != nil {
		return nil
	}
	return got
}

// AppendDurations adds one passing duration per gate to root's history.
func AppendDurations(e env.Env, root string, add map[string]int64) error {
	if len(add) == 0 {
		return nil
	}
	path, err := SiblingPath(e, root, durationsExt)
	if err != nil {
		return err
	}
	all := LoadDurations(e, root)
	if all == nil {
		all = map[string][]int64{}
	}
	for name, ms := range add {
		all[name] = append(all[name], ms)
		if n := len(all[name]); n > maxSamples {
			all[name] = all[name][n-maxSamples:]
		}
	}
	data, err := json.Marshal(all)
	if err != nil {
		return err
	}
	return WriteAtomic(path, ".durations-", data)
}
