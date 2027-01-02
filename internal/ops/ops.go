package ops

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/many-question/seancer/internal/proto"
)

//go:embed probe.py
var probe string

type Manager struct {
	Fleet  Fleet
	Runner Runner
}

type Options struct {
	Reason       string `json:"reason"`
	Op           string `json:"op"`
	Amount       string `json:"amount"`
	Cap          string `json:"cap"`
	Refill       string `json:"refill_amount"`
	Period       string `json:"period_s"`
	CPU          string `json:"cpu"`
	MemoryMB     string `json:"memory_mb"`
	Node         string `json:"node"`
	All          bool   `json:"all"`
	User         string `json:"user"`
	Desc         string `json:"desc"`
	Quota        string `json:"quota"`
	Lines        int    `json:"lines"`
	Path         string `json:"path"`
	Restart      bool   `json:"restart"`
	Force        bool   `json:"force"`
	WithManifest bool   `json:"with_manifest"`
}

type Row struct {
	Node    string `json:"node"`
	Role    string `json:"role"`
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
	Elapsed int64  `json:"elapsed_ms"`
	Data    any    `json:"data,omitempty"`
}
type Result struct {
	OK      bool   `json:"ok"`
	Fleet   string `json:"fleet"`
	Entry   string `json:"entry"`
	Results []Row  `json:"results"`
}
type object = map[string]any

func validate(action string, o Options) error {
	switch action {
	case "status", "service status", "pdk list", "user list":
	case "drain on", "drain off":
		if len([]rune(o.Reason)) > 256 || strings.IndexFunc(o.Reason, unicode.IsControl) >= 0 || action == "drain off" && o.Reason != "" {
			return errors.New("invalid drain reason")
		}
	case "logs":
		if o.Node == "" || o.Lines < 0 || o.Lines > 10000 {
			return errors.New("logs requires a node and 1..10000 lines")
		}
	case "user credit", "user budget", "user show", "user limits", "user create", "user enable", "user disable", "key list", "key create", "key revoke", "quota set":
		if !alias.MatchString(o.User) {
			return errors.New("invalid user or key identifier")
		}
		if action == "user limits" {
			if o.CPU == "" && o.MemoryMB == "" {
				return errors.New("expected --cpu or --memory-mb")
			}
			for _, v := range []string{o.CPU, o.MemoryMB} {
				if v != "" && v != "default" {
					if _, err := strconv.ParseUint(v, 10, 63); err != nil {
						return errors.New("invalid user limit")
					}
				}
			}
		}
		if action == "user credit" {
			n, err := strconv.ParseFloat(o.Amount, 64)
			if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || o.Op != "set" && (n < 0 || o.Op != "add" && o.Op != "sub") {
				return errors.New("invalid credit adjustment")
			}
		}
		if action == "user budget" {
			if o.Cap == "" && o.Refill == "" && o.Period == "" {
				return errors.New("missing budget options")
			}
			for _, v := range []string{o.Cap, o.Refill} {
				if v == "" || v == "default" {
					continue
				}
				n, err := strconv.ParseFloat(v, 64)
				if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 1e-6 {
					return errors.New("invalid budget amount")
				}
			}
			if o.Period != "" && o.Period != "default" {
				if n, err := strconv.ParseInt(o.Period, 10, 64); err != nil || n <= 0 || n > math.MaxInt64/1000000000 {
					return errors.New("invalid budget period")
				}
			}
		}
		if action == "key revoke" && !strings.HasPrefix(o.User, "key_") && len(o.User) != 8 {
			return errors.New("expected key ID or 8-character prefix")
		}
		if strings.IndexFunc(o.Desc, unicode.IsControl) >= 0 || strings.HasPrefix(o.Desc, "--config") {
			return errors.New("invalid description")
		}
		if (action == "quota set" || o.Quota != "") && o.Quota != "default" {
			size := o.Quota
			if _, err := strconv.ParseUint(size, 10, 63); err == nil {
				size += "B"
			}
			if _, err := proto.ParseBytes(size); err != nil {
				return errors.New("invalid quota")
			}
		}
	case "service reload", "service start", "service stop", "service restart", "deploy bin", "deploy adapter":
		if o.Node == "" && !o.All {
			return errors.New("select a node or --all")
		}
	default:
		return errors.New("unknown operation")
	}
	if o.All && !(strings.HasPrefix(action, "drain ") || strings.HasPrefix(action, "service ") || strings.HasPrefix(action, "deploy ") || action == "quota set") {
		return errors.New("unsupported --all")
	}
	if o.Force && !(action == "service stop" || action == "service restart" || strings.HasPrefix(action, "deploy ") && o.Restart) {
		return errors.New("force requires stop or restart")
	}
	return nil
}

func (m *Manager) Execute(ctx context.Context, action string, o Options) (Result, error) {
	if err := validate(action, o); err != nil {
		return Result{}, err
	}
	inspect := action == "status" || action == "service status" || action == "pdk list"
	deploy := strings.HasPrefix(action, "deploy ")
	rolling := deploy || strings.HasPrefix(action, "service ") && !inspect
	nodes, err := m.Fleet.targets(o.Node, o.All || inspect && o.Node == "", rolling)
	if err != nil {
		return Result{}, err
	}
	var files []artifact
	if deploy {
		files, err = artifacts(action, o)
		if err != nil {
			return Result{}, err
		}
		if action == "deploy adapter" {
			for _, n := range nodes {
				if n.Adapter == "" {
					return Result{}, fmt.Errorf("%s: adapter_dir required", n.Name)
				}
			}
		}
	}
	result := Result{OK: true, Fleet: m.Fleet.Meta.Name, Entry: m.Fleet.Meta.Entry, Results: make([]Row, len(nodes))}
	run := func(i int) {
		n := nodes[i]
		started := time.Now()
		timeout := 2 * time.Minute
		if deploy {
			timeout = 30 * time.Minute
		}
		call, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		data, e := m.one(call, n, action, o, files)
		row := Row{Node: n.Name, Role: n.Role, OK: e == nil, Data: data, Elapsed: time.Since(started).Milliseconds()}
		if e != nil {
			row.Error = e.Error()
		}
		result.Results[i] = row
	}
	if inspect {
		var wg sync.WaitGroup
		for i := range nodes {
			wg.Go(func() { run(i) })
		}
		wg.Wait()
	} else {
		for i := range nodes {
			run(i)
			if !result.Results[i].OK && (rolling || ctx.Err() != nil) {
				result.Results = result.Results[:i+1]
				break
			}
		}
	}
	for _, row := range result.Results {
		result.OK = result.OK && row.OK
	}
	return result, nil
}

func (m *Manager) one(ctx context.Context, n Node, action string, o Options, files []artifact) (any, error) {
	switch action {
	case "status", "service status":
		return m.inspect(ctx, n, "status")
	case "user list":
		return m.inspect(ctx, n, "users")
	case "pdk list":
		return m.inspect(ctx, n, "pdks")
	case "logs":
		lines := o.Lines
		if lines == 0 {
			lines = 100
		}
		var host, script string
		if n.LogFile != "" {
			host = n.SSH
			script = fmt.Sprintf("tail -n %d -- %s", lines, quote(n.LogFile))
		} else {
			host, script = n.system("journalctl", fmt.Sprintf("-u %s --no-pager -n %d", quote(n.Service), lines))
		}
		b, err := m.Runner.Run(ctx, host, script)
		if err != nil {
			return nil, err
		}
		return string(b), nil
	case "service reload", "service start", "service stop", "service restart":
		return nil, m.service(ctx, n, strings.TrimPrefix(action, "service "), o.Force)
	case "deploy bin", "deploy adapter":
		return m.deploy(ctx, n, files, o)
	}
	args := strings.Fields(action)
	if strings.HasPrefix(action, "drain ") {
		if o.Reason != "" {
			args = append(args, "--reason", o.Reason)
		}
	} else {
		args = append(args, o.User)
	}
	if action == "user credit" {
		args = append(args, o.Op, o.Amount)
	}
	if action == "user budget" {
		if o.Cap != "" {
			args = append(args, "--cap", o.Cap)
		}
		if o.Refill != "" {
			args = append(args, "--refill-amount", o.Refill)
		}
		if o.Period != "" {
			args = append(args, "--period-s", o.Period)
		}
	}
	if action == "user limits" {
		if o.CPU != "" {
			args = append(args, "--cpu", o.CPU)
		}
		if o.MemoryMB != "" {
			args = append(args, "--memory-mb", o.MemoryMB)
		}
	}
	if action == "user create" && o.Quota != "" {
		args = append(args, "--quota", o.Quota)
	}
	if action == "quota set" {
		args = append(args, o.Quota)
	}
	if action == "key create" && o.Desc != "" {
		args = append(args, "--desc", o.Desc)
	}
	out, err := m.Runner.Run(ctx, n.SSH, n.admin(args...))
	if err != nil {
		return nil, err
	}
	switch action {
	case "user show", "drain on", "drain off":
		var data object
		if err := json.Unmarshal(out, &data); err != nil {
			return nil, err
		}
		return data, nil
	case "key list":
		return parseKeys(string(out))
	case "key create":
		token := strings.TrimSpace(string(out))
		if !tokenPattern.MatchString(token) {
			return nil, errors.New("invalid key creation response")
		}
		return object{"token": token}, nil
	case "user create":
		return object{"user_id": strings.TrimSpace(string(out))}, nil
	}
	return nil, nil
}

var tokenPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
var keyLine = regexp.MustCompile(`^(\S+) (\S+) (".*") (\S+) (\S+)$`)

func parseKeys(out string) ([]object, error) {
	keys := []object{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		fields := keyLine.FindStringSubmatch(strings.TrimSpace(line))
		if fields == nil {
			return nil, errors.New("invalid key list response")
		}
		desc, err := strconv.Unquote(fields[3])
		if err != nil {
			return nil, errors.New("invalid key description")
		}
		status := "active"
		if fields[5] != "active" {
			status = "revoked"
		}
		key := object{"key_id": fields[1], "key_prefix": fields[2], "description": desc, "created_at": fields[4], "status": status}
		if status == "revoked" {
			key["revoked_at"] = fields[5]
		}
		keys = append(keys, key)
	}
	return keys, nil
}

func adminStatus(out string) (object, error) {
	admin := object{}
	if head, reason, ok := strings.Cut(out, " drain_reason="); ok {
		out = head
		if text, err := strconv.Unquote(strings.TrimSpace(reason)); err == nil {
			admin["drain_reason"] = text
		}
	}
	for _, kv := range strings.Fields(out) {
		k, v, _ := strings.Cut(kv, "=")
		switch k {
		case "instance_id", "journal_mode", "isolation":
			admin[k] = v
		case "users", "pending_fs_ops", "free_bytes", "queued", "running", "active_tasks", "trash":
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				return nil, errors.New("invalid admin status")
			}
			admin[k] = n
		case "sandbox_verified", "draining":
			admin[k] = v == "true"
		}
	}
	if admin["running"] == nil || admin["instance_id"] == nil || admin["instance_id"] == "" {
		return nil, errors.New("incomplete admin status")
	}
	return admin, nil
}

func (m *Manager) inspect(ctx context.Context, n Node, action string) (any, error) {
	script := words("python3", "-", action, n.Service, n.Scope, n.Bin, n.Config, n.Data, n.Adapter, n.PDKs, n.PDKRoot, n.Spectre) + " <<'PY'\n" + probe + "\nPY"
	if action == "status" {
		script = n.environment() + script
	}
	out, err := m.Runner.Run(ctx, n.SSH, script)
	if err != nil {
		if action == "status" {
			return object{"ssh": remoteFailure(err)}, err
		}
		return nil, err
	}
	if action != "status" {
		var list []object
		if json.Unmarshal(out, &list) != nil {
			return nil, errors.New("invalid remote list")
		}
		return list, nil
	}
	var data object
	if json.Unmarshal(out, &data) != nil || data == nil {
		return object{"ssh": true}, errors.New("invalid status response")
	}
	data["ssh"] = true
	if hash, ok := data["sha256"].(string); ok && len(hash) >= 12 {
		data["sha12"] = hash[:12]
	}
	raw, _ := data["admin"].(string)
	admin, err := adminStatus(raw)
	data["admin"] = admin
	if err != nil {
		return data, err
	}
	if missing, ok := data["unavailable"].([]any); ok && len(missing) > 0 {
		return data, fmt.Errorf("unavailable: %v", missing)
	}
	return data, nil
}

func (m *Manager) check(ctx context.Context, n Node, guard bool) error {
	out, err := m.Runner.Run(ctx, n.SSH, n.admin("status"))
	if err != nil {
		return fmt.Errorf("admin status: %w", err)
	}
	status, err := adminStatus(string(out))
	if err != nil {
		return err
	}
	if running := status["running"].(int64); guard && running > 0 {
		return fmt.Errorf("running=%d; stop or restart refused without --force", running)
	}
	return nil
}

func (m *Manager) service(ctx context.Context, n Node, action string, force bool) error {
	if action == "reload" {
		if _, err := m.Runner.Run(ctx, n.SSH, n.admin("check")); err != nil {
			return fmt.Errorf("admin check: %w", err)
		}
	} else if action != "start" && !force {
		if err := m.check(ctx, n, true); err != nil {
			return err
		}
	}
	host, script := n.system("systemctl", action+" "+quote(n.Service))
	if _, err := m.Runner.Run(ctx, host, script); err != nil {
		return fmt.Errorf("systemctl %s: %w", action, err)
	}
	if action == "stop" {
		return nil
	}
	host, script = n.system("systemctl", "is-active --quiet "+quote(n.Service))
	if _, err := m.Runner.Run(ctx, host, script); err != nil {
		return fmt.Errorf("service inactive: %w", err)
	}
	// Reload only acknowledges the signal. The on-disk config may still be
	// rejected, and running admin status against it could create a new DB.
	if action == "reload" {
		return nil
	}
	return m.check(ctx, n, false)
}
