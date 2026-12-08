package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

const defaultConfiguration = `# Managed by luci-app-mihomo.
mixed-port: 7890
mode: rule
log-level: info
external-controller-unix: /run/mihomo/mihomo.sock
`

type ConfigManager struct {
	opts    Options
	service Service
	mu      sync.Mutex
}

type configSnapshot struct {
	Content  string `json:"content"`
	Revision string `json:"revision"`
}

type applyResult struct {
	Revision          string `json:"revision"`
	ServiceReloaded   bool   `json:"serviceReloaded"`
	ServiceWasRunning bool   `json:"serviceWasRunning"`
}

type fileChange struct {
	Path string
	Data []byte
}

type transactionRecord struct {
	Files []transactionFile `json:"files"`
}

type transactionFile struct {
	Path       string `json:"path"`
	BackupPath string `json:"backupPath"`
	Existed    bool   `json:"existed"`
}

func newConfigManager(opts Options) (*ConfigManager, error) {
	manager := &ConfigManager{opts: opts, service: opts.Service}
	if manager.service == nil {
		manager.service = &initService{script: opts.ServiceScript, controllerSocket: opts.ControllerSocket}
	}
	if err := manager.initialize(); err != nil {
		return nil, err
	}
	return manager, nil
}

func (manager *ConfigManager) initialize() error {
	if err := os.MkdirAll(manager.opts.ConfigDir, 0o700); err != nil {
		return fmt.Errorf("create Mihomo configuration directory: %w", err)
	}
	recovered, err := manager.recoverTransaction()
	if err != nil {
		return fmt.Errorf("recover interrupted configuration transaction: %w", err)
	}
	if recovered {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		running, err := manager.service.Running(ctx)
		if err != nil {
			return fmt.Errorf("determine Mihomo state after transaction recovery: %w", err)
		}
		if running {
			if err := manager.service.Action(ctx, "restart"); err != nil {
				return fmt.Errorf("restart Mihomo after transaction recovery: %w", err)
			}
			if err := manager.waitHealthy(ctx); err != nil {
				return fmt.Errorf("Mihomo is unhealthy after transaction recovery: %w", err)
			}
		}
	}
	exists, err := fileExists(manager.opts.ConfigFile)
	if err != nil {
		return err
	}
	if !exists {
		if err := atomicWrite(manager.opts.ConfigFile, []byte(defaultConfiguration), 0o600); err != nil {
			return fmt.Errorf("create configuration: %w", err)
		}
		return nil
	}
	current, err := readLimitedFile(manager.opts.ConfigFile, maxRequestBytes)
	if err != nil {
		return err
	}
	reconciled, err := prepareConfigYAML(current)
	if err != nil {
		return err
	}
	if bytes.Equal(current, reconciled) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := manager.validate(ctx, reconciled); err != nil {
		return fmt.Errorf("validate reconciled configuration: %w", err)
	}
	if _, _, err := manager.commit(ctx, []fileChange{{Path: manager.opts.ConfigFile, Data: reconciled}}); err != nil {
		return fmt.Errorf("reconcile configuration: %w", err)
	}
	return nil
}

func (manager *ConfigManager) Config() (configSnapshot, error) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	data, err := readLimitedFile(manager.opts.ConfigFile, maxRequestBytes)
	if err != nil {
		return configSnapshot{}, err
	}
	return configSnapshot{
		Content:  string(data),
		Revision: revision(data),
	}, nil
}

func (manager *ConfigManager) Apply(ctx context.Context, content, expectedRevision string) (applyResult, error) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if len(content) > maxRequestBytes {
		return applyResult{}, apiError(413, "configuration_too_large", "Configuration exceeds 4 MiB", nil)
	}
	current, err := readLimitedFile(manager.opts.ConfigFile, maxRequestBytes)
	if err != nil {
		return applyResult{}, err
	}
	if revision(current) != expectedRevision {
		return applyResult{}, apiError(409, "revision_conflict", "The configuration changed; reload it before applying", map[string]string{"currentRevision": revision(current)})
	}
	prepared, err := prepareConfigYAML([]byte(content))
	if err != nil {
		return applyResult{}, apiError(422, "invalid_yaml", err.Error(), nil)
	}
	if err := manager.validate(ctx, prepared); err != nil {
		return applyResult{}, err
	}
	reloaded, running, err := manager.commit(ctx, []fileChange{
		{Path: manager.opts.ConfigFile, Data: prepared},
	})
	if err != nil {
		return applyResult{}, err
	}
	return applyResult{
		Revision:          revision(prepared),
		ServiceReloaded:   reloaded,
		ServiceWasRunning: running,
	}, nil
}

func prepareConfigYAML(raw []byte) ([]byte, error) {
	root, err := parseYAMLDocument(raw, "configuration")
	if err != nil {
		return nil, err
	}
	if hasExactControllerSocket(root) {
		return raw, nil
	}
	if patched, ok := patchControllerSocketInPlace(raw, root); ok {
		return patched, nil
	}
	return nil, fmt.Errorf("external-controller-unix must be set to %s as a single-line top-level key", defaultControllerSocket)
}

func hasExactControllerSocket(root *yaml.Node) bool {
	const controllerKey = "external-controller-unix"
	occurrences := 0
	var value *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == controllerKey {
			occurrences++
			if value == nil {
				value = root.Content[i+1]
			}
		}
	}
	return occurrences == 1 &&
		value != nil &&
		value.Kind == yaml.ScalarNode &&
		value.Tag == "!!str" &&
		value.Alias == nil &&
		value.Value == defaultControllerSocket
}

func patchControllerSocketInPlace(raw []byte, root *yaml.Node) ([]byte, bool) {
	if root.Style == yaml.FlowStyle {
		return nil, false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return []byte("external-controller-unix: " + defaultControllerSocket + "\n"), true
	}

	lineEnding := "\n"
	if bytes.Contains(raw, []byte("\r\n")) {
		lineEnding = "\r\n"
	}
	normalized := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines := strings.Split(strings.TrimSuffix(normalized, "\n"), "\n")

	indent := ""
	if len(root.Content) > 0 && root.Content[0].Column > 1 {
		indent = strings.Repeat(" ", root.Content[0].Column-1)
	}
	controllerLine := indent + "external-controller-unix: " + defaultControllerSocket

	const controllerKey = "external-controller-unix"
	var occIndices []int
	keyLineCounts := make(map[int]int, len(root.Content)/2)
	for i := 0; i+1 < len(root.Content); i += 2 {
		keyLineCounts[root.Content[i].Line]++
		if root.Content[i].Value == controllerKey {
			occIndices = append(occIndices, i)
		}
	}

	if len(occIndices) == 0 {
		insertAt := len(lines)
		for idx := len(lines) - 1; idx >= 0; idx-- {
			trimmed := strings.TrimSpace(lines[idx])
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			if trimmed == "..." {
				insertAt = idx
			}
			break
		}
		updated := make([]string, 0, len(lines)+1)
		updated = append(updated, lines[:insertAt]...)
		updated = append(updated, controllerLine)
		updated = append(updated, lines[insertAt:]...)
		lines = updated
	} else {
		removeLine := make(map[int]bool)
		for pos, idx := range occIndices {
			keyNode := root.Content[idx]
			valNode := root.Content[idx+1]
			if keyNode.Line < 1 || keyNode.Line > len(lines) ||
				valNode.Kind != yaml.ScalarNode ||
				valNode.Style == yaml.LiteralStyle ||
				valNode.Style == yaml.FoldedStyle ||
				strings.Contains(valNode.Value, "\n") ||
				(valNode.Line != keyNode.Line && valNode.Line != 0) ||
				keyLineCounts[keyNode.Line] != 1 {
				return nil, false
			}
			keyIndentLen := 0
			if keyNode.Column > 1 {
				keyIndentLen = keyNode.Column - 1
			}
			// Guard against multiline wrapped plain/quoted scalars whose continuation
			// lines are indented deeper than the key itself.
			for next := keyNode.Line; next < len(lines); next++ {
				trimmed := strings.TrimSpace(lines[next])
				if trimmed == "" || strings.HasPrefix(trimmed, "#") {
					continue
				}
				nextIndentLen := len(lines[next]) - len(strings.TrimLeft(lines[next], " "))
				if nextIndentLen > keyIndentLen {
					return nil, false
				}
				break
			}
			lineIdx := keyNode.Line - 1
			if pos == 0 {
				lines[lineIdx] = strings.Repeat(" ", keyIndentLen) + "external-controller-unix: " + defaultControllerSocket
			} else {
				removeLine[lineIdx] = true
			}
		}
		if len(removeLine) > 0 {
			filtered := make([]string, 0, len(lines)-len(removeLine))
			for idx, line := range lines {
				if !removeLine[idx] {
					filtered = append(filtered, line)
				}
			}
			lines = filtered
		}
	}

	candidate := []byte(strings.Join(lines, lineEnding) + lineEnding)
	reRoot, err := parseYAMLDocument(candidate, "configuration")
	if err != nil || !hasExactControllerSocket(reRoot) {
		return nil, false
	}
	return candidate, true
}

func parseYAMLDocument(data []byte, label string) (*yaml.Node, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		data = []byte("{}\n")
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := decoder.Decode(&doc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", label, err)
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s must contain a YAML mapping at its root", label)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("%s must contain exactly one YAML document", label)
		}
		return nil, fmt.Errorf("parse %s: %w", label, err)
	}
	return doc.Content[0], nil
}

func (manager *ConfigManager) validate(ctx context.Context, candidateYAML []byte) error {
	path := "/tmp/mihomo-config.yaml.new"
	_ = os.Remove(path)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return apiError(500, "validation_staging_failed", "Could not stage the configuration for validation", err.Error())
	}
	if _, err = file.Write(candidateYAML); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path)
		return apiError(500, "validation_staging_failed", "Could not stage the configuration for validation", err.Error())
	}
	defer os.Remove(path)
	validate := manager.opts.Validate
	if validate == nil {
		validate = func(ctx context.Context, candidate string) error {
			validationCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
			defer cancel()
			message, err := runCappedCommand(validationCtx, manager.opts.MihomoBinary, []string{"-t", "-d", manager.opts.ConfigDir, "-f", candidate}, 32<<10)
			if err == nil {
				return nil
			}
			if message == "" {
				message = err.Error()
			}
			return errors.New(message)
		}
	}
	if err := validate(ctx, path); err != nil {
		return apiError(422, "mihomo_validation_failed", "Mihomo rejected the configuration", err.Error())
	}
	return nil
}

func (manager *ConfigManager) commit(ctx context.Context, changes []fileChange) (bool, bool, error) {
	running, err := manager.service.Running(ctx)
	if err != nil {
		return false, false, apiError(502, "service_state_failed", "Could not determine Mihomo service state", err.Error())
	}
	record, err := manager.beginTransaction(changes)
	if err != nil {
		return false, running, apiError(500, "transaction_failed", "Could not prepare the configuration transaction", err.Error())
	}
	for _, change := range changes {
		if err := atomicWrite(change.Path, change.Data, 0o600); err != nil {
			_ = manager.restoreTransaction(record)
			return false, running, apiError(500, "configuration_write_failed", "Could not atomically replace the configuration", err.Error())
		}
	}
	if !running {
		if err := manager.finishTransaction(record); err != nil {
			restoreError := manager.restoreTransaction(record)
			details := map[string]interface{}{"cause": err.Error(), "rolledBack": restoreError == nil}
			if restoreError != nil {
				details["rollbackError"] = restoreError.Error()
			}
			return false, false, apiError(500, "transaction_finalize_failed", "Could not safely commit the configuration transaction", details)
		}
		return false, false, nil
	}
	if err := manager.service.Action(ctx, "reload"); err != nil {
		return false, true, manager.rollbackAfterReload(ctx, record, "Mihomo reload failed", err)
	}
	if err := manager.waitHealthy(ctx); err != nil {
		return false, true, manager.rollbackAfterReload(ctx, record, "Mihomo did not become healthy after reload", err)
	}
	if err := manager.finishTransaction(record); err != nil {
		return false, true, manager.rollbackAfterReload(ctx, record, "Could not safely commit the configuration transaction", err)
	}
	return true, true, nil
}

func (manager *ConfigManager) waitHealthy(ctx context.Context) error {
	health := manager.opts.HealthCheck
	if health == nil {
		return nil
	}
	deadline := time.Now().Add(manager.opts.HealthTimeout)
	var lastError error
	for {
		probeCtx, cancel := context.WithTimeout(ctx, time.Second)
		lastError = health(probeCtx)
		cancel()
		if lastError == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return lastError
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (manager *ConfigManager) rollbackAfterReload(ctx context.Context, record transactionRecord, message string, cause error) error {
	restoreError := manager.restoreTransaction(record)
	recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	restartError := manager.service.Action(recoveryCtx, "restart")
	details := map[string]interface{}{"cause": cause.Error(), "rolledBack": restoreError == nil, "oldServiceRestarted": restartError == nil}
	if restoreError != nil {
		details["rollbackError"] = restoreError.Error()
	}
	if restartError != nil {
		details["restartError"] = restartError.Error()
	}
	return apiError(502, "reload_rolled_back", message+"; the previous configuration was restored", details)
}

func (manager *ConfigManager) beginTransaction(changes []fileChange) (transactionRecord, error) {
	record := transactionRecord{}
	complete := false
	defer func() {
		if complete {
			return
		}
		for _, entry := range record.Files {
			_ = os.Remove(entry.BackupPath)
		}
	}()
	for index, change := range changes {
		existed, err := fileExists(change.Path)
		if err != nil {
			return record, err
		}
		entry := transactionFile{Path: change.Path, Existed: existed, BackupPath: fmt.Sprintf("%s.backup-%d", manager.transactionPath(), index)}
		record.Files = append(record.Files, entry)
		if existed {
			if err := copyFile(change.Path, entry.BackupPath, 0o600); err != nil {
				return record, err
			}
		}
	}
	data, err := json.Marshal(record)
	if err != nil {
		return record, err
	}
	if err := atomicWrite(manager.transactionPath(), append(data, '\n'), 0o600); err != nil {
		return record, err
	}
	complete = true
	return record, nil
}

func (manager *ConfigManager) restoreTransaction(record transactionRecord) error {
	var failures []string
	for _, entry := range record.Files {
		if entry.Existed {
			if err := copyFile(entry.BackupPath, entry.Path, 0o600); err != nil {
				failures = append(failures, fmt.Sprintf("%s: %v", entry.Path, err))
			}
		} else if err := os.Remove(entry.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, fmt.Sprintf("%s: %v", entry.Path, err))
		}
	}
	if len(failures) > 0 {
		return errors.New(strings.Join(failures, "; "))
	}
	return manager.finishTransaction(record)
}

func (manager *ConfigManager) recoverTransaction() (bool, error) {
	data, err := os.ReadFile(manager.transactionPath())
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var record transactionRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return false, err
	}
	return true, manager.restoreTransaction(record)
}

func (manager *ConfigManager) finishTransaction(record transactionRecord) error {
	if err := os.Remove(manager.transactionPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := syncDirectory(manager.opts.ConfigDir); err != nil {
		return err
	}
	for _, entry := range record.Files {
		_ = os.Remove(entry.BackupPath)
	}
	_ = syncDirectory(manager.opts.ConfigDir)
	return nil
}

func (manager *ConfigManager) transactionPath() string {
	return filepath.Join(manager.opts.ConfigDir, ".luci-mihomo-transaction.json")
}
