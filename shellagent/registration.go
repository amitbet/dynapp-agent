package shellagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type remoteEnvironmentRecord struct {
	ID           string         `json:"id"`
	Name         string         `json:"name"`
	Endpoint     string         `json:"endpoint"`
	State        string         `json:"state"`
	Capabilities []string       `json:"capabilities"`
	Transport    map[string]any `json:"transport"`
}

type registerEnvironmentResponse struct {
	Environment      remoteEnvironmentRecord `json:"environment"`
	DeviceCredential string                  `json:"deviceCredential"`
}

func dynerJSON(ctx context.Context, client *http.Client, method, rawURL, bearer string, body any) ([]byte, int, error) {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reader = bytes.NewReader(payload)
	}
	request, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return nil, 0, err
	}
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, 0, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, response.StatusCode, err
	}
	return data, response.StatusCode, nil
}

func dynerAPIURL(base, path string) (string, error) {
	parsed, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil {
		return "", err
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/") + path
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String(), nil
}

func RegisterRemoteEnvironment(ctx context.Context, client *http.Client, baseURL, bearer string, body map[string]any) (registerEnvironmentResponse, error) {
	endpoint, err := dynerAPIURL(baseURL, "/api/v1/remote-environments")
	if err != nil {
		return registerEnvironmentResponse{}, err
	}
	data, status, err := dynerJSON(ctx, client, http.MethodPost, endpoint, bearer, body)
	if err != nil {
		return registerEnvironmentResponse{}, err
	}
	if status < 200 || status >= 300 {
		return registerEnvironmentResponse{}, fmt.Errorf("Dyner environment registration failed: HTTP %d", status)
	}
	var payload registerEnvironmentResponse
	if err := json.Unmarshal(data, &payload); err != nil {
		return registerEnvironmentResponse{}, err
	}
	if payload.Environment.ID == "" || payload.DeviceCredential == "" {
		return registerEnvironmentResponse{}, fmt.Errorf("Dyner did not return a device credential")
	}
	return payload, nil
}

func UpdateRemoteEnvironment(ctx context.Context, client *http.Client, baseURL, bearer, environmentID string, body map[string]any) error {
	endpoint, err := dynerAPIURL(baseURL, "/api/v1/remote-environments/"+url.PathEscape(environmentID))
	if err != nil {
		return err
	}
	_, status, err := dynerJSON(ctx, client, http.MethodPatch, endpoint, bearer, body)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return errEnvironmentNotFound
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("Dyner environment update failed: HTTP %d", status)
	}
	return nil
}

// ReportDeviceListener tells Dyner this agent's listener endpoint,
// certificate, and capabilities with the device credential, which the agent always has (its
// account token lives only in memory). lanAccess is set only when the user
// changed the listener on this computer, so the account's request follows
// that decision.
func ReportDeviceListener(ctx context.Context, client *http.Client, config Config, endpoint string, hashes []map[string]string, lanAccess *bool) error {
	if config.DeviceCredential == "" || config.EnvironmentID == "" || config.DynerBaseURL == "" {
		return nil
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	target, err := dynerAPIURL(config.DynerBaseURL, "/api/v1/remote-environments/"+url.PathEscape(config.EnvironmentID))
	if err != nil {
		return err
	}
	// What this machine offers goes with it: the device credential always
	// works, while the account token can expire and would otherwise leave
	// Dyner with the list from before an update.
	body := map[string]any{"endpoint": endpoint, "serverCertificateHashes": hashes, "capabilities": DefaultListenerCapabilities()}
	if lanAccess != nil {
		body["lanAccess"] = *lanAccess
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPatch, target, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "DynApp-Device "+config.DeviceCredential)
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("Dyner listener report failed: HTTP %d", response.StatusCode)
	}
	return nil
}

// MergeRemoteEnvironment atomically transfers grants, browser identities, and
// outstanding pairings from a superseded record to the surviving environment.
// Keeping this as a distinct endpoint makes rollout safe: an older Dyner
// returns 404 and the agent retains the legacy record for a later retry.
func MergeRemoteEnvironment(ctx context.Context, client *http.Client, baseURL, bearer, targetEnvironmentID, sourceEnvironmentID string) error {
	endpoint, err := dynerAPIURL(baseURL, "/api/v1/remote-environments/"+url.PathEscape(targetEnvironmentID)+"/merge")
	if err != nil {
		return err
	}
	_, status, err := dynerJSON(ctx, client, http.MethodPost, endpoint, bearer, map[string]any{
		"sourceEnvironmentId": sourceEnvironmentID,
	})
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("Dyner environment merge failed: HTTP %d", status)
	}
	return nil
}

// errEnvironmentNotFound means Dyner no longer knows the environment id the
// agent saved (revoked or deleted server-side). The agent must register again
// instead of retrying the update forever.
var errEnvironmentNotFound = errors.New("Dyner environment update failed: HTTP 404 (environment no longer exists)")

func RevokeRemoteEnvironment(ctx context.Context, client *http.Client, baseURL, bearer, environmentID string) error {
	if environmentID == "" {
		return nil
	}
	endpoint, err := dynerAPIURL(baseURL, "/api/v1/remote-environments/"+url.PathEscape(environmentID))
	if err != nil {
		return err
	}
	_, status, err := dynerJSON(ctx, client, http.MethodDelete, endpoint, bearer, nil)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 && status != http.StatusNotFound && status != http.StatusGone {
		return fmt.Errorf("Dyner environment revoke failed: HTTP %d", status)
	}
	return nil
}

func ListRemoteEnvironments(ctx context.Context, client *http.Client, baseURL, bearer string) ([]remoteEnvironmentRecord, error) {
	endpoint, err := dynerAPIURL(baseURL, "/api/v1/remote-environments")
	if err != nil {
		return nil, err
	}
	data, status, err := dynerJSON(ctx, client, http.MethodGet, endpoint, bearer, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("Dyner environment list failed: HTTP %d", status)
	}
	var payload struct {
		Environments []remoteEnvironmentRecord `json:"environments"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, err
	}
	return payload.Environments, nil
}

func (s *Server) certificateHashes() ([]map[string]string, error) {
	hash, err := s.LANCertificateHash()
	if err != nil {
		return nil, err
	}
	return []map[string]string{hash}, nil
}

func (s *Server) ensureListenerRegistration(ctx context.Context) error {
	s.registrationMu.Lock()
	defer s.registrationMu.Unlock()
	s.mu.Lock()
	config := s.Config
	token := s.AccountToken
	s.mu.Unlock()
	if config.resolvedListenerMode() == ListenerOff || token == "" || config.DynerBaseURL == "" {
		return nil
	}
	hashes, err := s.certificateHashes()
	if err != nil {
		return err
	}
	endpoint := config.ListenerEndpoint()
	name := config.ListenerName
	if name == "" {
		name = DefaultListenerName()
	}
	capabilities := DefaultListenerCapabilities()
	transport := map[string]any{
		"kind":                    "lan",
		"endpoint":                endpoint,
		"serverCertificateHashes": hashes,
	}
	if config.RelayEnabled {
		transport["relay"] = map[string]any{"provider": "cloudflare", "shellEnabled": true}
	}
	if config.EnvironmentID != "" && config.DeviceCredential != "" {
		err := UpdateRemoteEnvironment(ctx, nil, config.DynerBaseURL, token, config.EnvironmentID, map[string]any{
			"name":                    name,
			"endpoint":                endpoint,
			"transport":               transport,
			"serverCertificateHashes": hashes,
			"capabilities":            capabilities,
		})
		if err == nil {
			if config.RelayEnabled && config.HostedEnvironmentID != "" && config.HostedEnvironmentID != config.EnvironmentID {
				if err := MergeRemoteEnvironment(ctx, nil, config.DynerBaseURL, token, config.EnvironmentID, config.HostedEnvironmentID); err != nil {
					return err
				}
				s.mu.Lock()
				s.Config.HostedEnvironmentID = ""
				s.Config.HostedDeviceCredential = ""
				s.Config.HostedName = ""
				snapshot := s.Config
				s.mu.Unlock()
				return SaveConfig(s.StateDir, snapshot)
			}
			return nil
		}
		if !errors.Is(err, errEnvironmentNotFound) {
			return err
		}
		// The saved environment was revoked or deleted on Dyner; drop the stale
		// device credential and register this listener as a new environment.
		log.Printf("DynApp Shell agent: environment %s no longer exists on Dyner; registering again", config.EnvironmentID)
		s.mu.Lock()
		s.Config.EnvironmentID = ""
		s.Config.DeviceCredential = ""
		s.mu.Unlock()
	}
	created, err := RegisterRemoteEnvironment(ctx, nil, config.DynerBaseURL, token, map[string]any{
		"name":                    name,
		"endpoint":                endpoint,
		"transport":               transport,
		"serverCertificateHashes": hashes,
		"capabilities":            capabilities,
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.Config.EnvironmentID = created.Environment.ID
	s.Config.DeviceCredential = created.DeviceCredential
	s.Config.ListenerName = created.Environment.Name
	if created.Environment.Name == "" {
		s.Config.ListenerName = name
	}
	legacyHostedID := s.Config.HostedEnvironmentID
	registeredSnapshot := s.Config
	s.mu.Unlock()
	// Persist the newly issued target credential before attempting the merge.
	// A transient merge failure can then retry without creating another record.
	if err := SaveConfig(s.StateDir, registeredSnapshot); err != nil {
		return err
	}
	if config.RelayEnabled && legacyHostedID != "" && legacyHostedID != created.Environment.ID {
		if err := MergeRemoteEnvironment(ctx, nil, config.DynerBaseURL, token, created.Environment.ID, legacyHostedID); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.Config.HostedEnvironmentID = ""
	s.Config.HostedDeviceCredential = ""
	s.Config.HostedName = ""
	snapshot := s.Config
	s.mu.Unlock()
	return SaveConfig(s.StateDir, snapshot)
}

func (config Config) listenerTransportEndpoint() (string, bool) {
	return config.ListenerEndpoint(), config.DeviceCredential != ""
}

func (s *Server) ensureHostedRegistration(ctx context.Context, enabled bool, name string) error {
	s.mu.Lock()
	config := s.Config
	token := s.AccountToken
	s.mu.Unlock()
	if token == "" || config.DynerBaseURL == "" {
		return fmt.Errorf("sign in to Dyner first (same account credential Electron stores in dyner/auth.json)")
	}
	if strings.TrimSpace(name) == "" {
		name = config.ListenerName
		if name == "" {
			name = config.HostedName
		}
		if name == "" {
			name = DefaultListenerName()
		}
	}
	capabilities := DefaultListenerCapabilities()
	targetID := config.EnvironmentID
	targetCredential := config.DeviceCredential
	legacyHostedID := config.HostedEnvironmentID
	if targetID == "" || targetCredential == "" {
		targetID = config.HostedEnvironmentID
		targetCredential = config.HostedDeviceCredential
	}
	if targetID == "" || targetCredential == "" {
		created, err := RegisterRemoteEnvironment(ctx, nil, config.DynerBaseURL, token, map[string]any{
			"name":         name,
			"transport":    map[string]any{"kind": "relay", "provider": "cloudflare", "shellEnabled": enabled},
			"capabilities": capabilities,
		})
		if err != nil {
			return err
		}
		targetID = created.Environment.ID
		targetCredential = created.DeviceCredential
	} else if err := UpdateRemoteEnvironment(ctx, nil, config.DynerBaseURL, token, targetID, map[string]any{
		"name": name, "capabilities": capabilities, "relayShellEnabled": enabled,
	}); err != nil {
		return err
	}
	if legacyHostedID != "" && legacyHostedID != targetID {
		if err := MergeRemoteEnvironment(ctx, nil, config.DynerBaseURL, token, targetID, legacyHostedID); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.Config.RelayEnabled = enabled
	s.Config.EnvironmentID = targetID
	s.Config.DeviceCredential = targetCredential
	s.Config.ListenerName = name
	s.Config.HostedEnvironmentID = ""
	s.Config.HostedDeviceCredential = ""
	s.Config.HostedName = ""
	snapshot := s.Config
	s.mu.Unlock()
	s.stopRelay()
	s.stopICE()
	if err := SaveConfig(s.StateDir, snapshot); err != nil {
		return err
	}
	s.startIdentitySync()
	// Enabling relay only permits it. The socket opens when a browser asks,
	// which the identity sync reports within one poll.
	return nil
}
