package ui

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
)

func validPreferences(p object) bool {
	_, live := p["live"].(bool)
	poll, _ := p["poll"].(string)
	return len(p) == 5 && live && slices.Contains([]string{"0", "5", "10", "30"}, poll) &&
		(p["scope"] == "关注" || p["scope"] == "全部") && (p["tail"] == "200" || p["tail"] == "500") &&
		(p["theme"] == "跟随系统" || p["theme"] == "浅色" || p["theme"] == "深色")
}

func (s *service) preferences(w http.ResponseWriter, r *http.Request) {
	path := filepath.Join(s.Config.Client.StateDir, "ui-prefs.json")
	var p object
	if r.Method == "PUT" {
		if !decode(w, r, &p) {
			return
		}
		if !validPreferences(p) {
			fail(w, 400, "invalid_preferences")
			return
		}
		if err := savePreferences(path, p); err != nil {
			fail(w, 500, "preferences_save_failed")
			return
		}
	} else {
		b, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(b, &p) != nil || !validPreferences(p) {
			p = object{"live": true, "poll": "10", "scope": "关注", "tail": "200", "theme": "跟随系统"}
		}
	}
	send(w, p)
}

func savePreferences(path string, p object) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".ui-prefs-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(p)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
