package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
)

const configFile = "reqtape.json"

// configKeys are the flags that reqtape.json may set. Each command uses those it has.
var configKeys = strings.Fields(`all allow-writes app db db-listen dir fail-on freeze-clock keep listen mask max-recordings mongo
	mongo-listen no-mask notify out-listen per-failure pg pg-listen read-only redis redis-listen set tcp tests
	timeout ui-listen upstream-ca workers`)

// parse reads the flags and fills in those that are missing from reqtape.json. It
// returns the command from there.
func parse(fs *flag.FlagSet, args []string) (command []string, err error) {
	fs.Parse(args)
	b, err := os.ReadFile(configFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if command, err = applyConfig(fs, b); err != nil {
		return nil, fmt.Errorf("%s: %w", configFile, err)
	}
	return command, nil
}

func applyConfig(fs *flag.FlagSet, b []byte) (command []string, err error) {
	config := map[string]any{}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := d.Decode(&config); err != nil {
		return nil, err
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	for key, v := range config {
		values, isList := v.([]any)
		if !isList {
			values = []any{v}
		}
		var texts []string
		for _, v := range values {
			switch v.(type) {
			case string, bool, json.Number:
				texts = append(texts, fmt.Sprint(v))
			default:
				return nil, fmt.Errorf("%q must be a text, a number, true, false or a list of them", key)
			}
		}
		if key == "cmd" {
			if !isList {
				return nil, errors.New(`"cmd" must be a list, e.g. ["node", "app.js"]`)
			}
			command = texts
			continue
		}
		if !slices.Contains(configKeys, key) {
			return nil, fmt.Errorf("unknown setting %q", key)
		}
		f := fs.Lookup(key)
		if f == nil {
			continue // belongs to another command
		}
		if list, ok := f.Value.(*textList); ok {
			*list = append(slices.Clone(*list), texts...)
			continue
		}
		if list, ok := f.Value.(*settings); ok {
			fromFlags := *list
			*list = nil
			for _, s := range texts {
				if err := list.Set(s); err != nil {
					return nil, fmt.Errorf("%q: %w", key, err)
				}
			}
			*list = append(*list, fromFlags...) // the last one wins
			continue
		}
		if given[key] {
			continue
		}
		if isList {
			return nil, fmt.Errorf("%q cannot be a list", key)
		}
		if err := fs.Set(key, texts[0]); err != nil {
			return nil, fmt.Errorf("%q: %w", key, err)
		}
	}
	return command, nil
}

// texts collects a repeated flag.
type textList []string

func (t *textList) String() string     { return strings.Join(*t, ", ") }
func (t *textList) Set(v string) error { *t = append(*t, v); return nil }
