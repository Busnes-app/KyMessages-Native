package config

import (
	"bytes"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
)

const (
	// FCMServiceAccountFileEnv names the Google service-account key file of the direct FCM sender.
	FCMServiceAccountFileEnv = "KY_FCM_SERVICE_ACCOUNT_FILE"
	maxFCMServiceAccountSize = 16 << 10
	fcmMinKeyBits            = 2048
)

// FCMServiceAccount is the part of a Google service-account key the FCM sender uses.
type FCMServiceAccount struct {
	ProjectID   string
	ClientEmail string
	TokenURI    string
	PrivateKey  *rsa.PrivateKey
}

func (FCMServiceAccount) String() string   { return "config.FCMServiceAccount" }
func (FCMServiceAccount) GoString() string { return "config.FCMServiceAccount" }

var fcmProjectID = regexp.MustCompile(`^[a-z][a-z0-9-]{4,61}[a-z0-9]$`)

// fcmFromEnv reads KY_FCM_SERVICE_ACCOUNT_FILE and refuses PUSH_RELAY_URL where there is no
// relay: in the hosted build, and next to the direct sender in any build. Unset is nil.
func fcmFromEnv() (*FCMServiceAccount, error) {
	relay := strings.TrimSpace(os.Getenv("PUSH_RELAY_URL")) != ""
	if HostedBuild && relay {
		return nil, errors.New("PUSH_RELAY_URL: this is a hosted build: push never goes through a relay; unset it (Android pushes go direct with " + FCMServiceAccountFileEnv + ")")
	}
	path := strings.TrimSpace(os.Getenv(FCMServiceAccountFileEnv))
	if path == "" {
		return nil, nil
	}
	if relay {
		return nil, errors.New(FCMServiceAccountFileEnv + " and PUSH_RELAY_URL are both set; keep one")
	}
	raw, err := readFCMFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", FCMServiceAccountFileEnv, err)
	}
	sa, err := parseFCMServiceAccount(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", FCMServiceAccountFileEnv, err)
	}
	return sa, nil
}

// readFCMFile reads a nonempty regular file of at most 16 KiB with mode 0400 or 0440 (a
// Kubernetes Secret, with fsGroup for 0440). Errors never quote it.
func readFCMFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot open the service account file")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || (info.Mode().Perm() != 0o400 && info.Mode().Perm() != 0o440) {
		return nil, errors.New("expected a regular file with mode 0400 or 0440")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxFCMServiceAccountSize+1))
	if err != nil || len(raw) > maxFCMServiceAccountSize || len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("expected a nonempty file of at most %d KiB", maxFCMServiceAccountSize>>10)
	}
	return raw, nil
}

func parseFCMServiceAccount(raw []byte) (*FCMServiceAccount, error) {
	var sa struct {
		Type        string `json:"type"`
		ProjectID   string `json:"project_id"`
		PrivateKey  string `json:"private_key"`
		ClientEmail string `json:"client_email"`
		TokenURI    string `json:"token_uri"`
	}
	// Never wrap the decode error: it can quote the key.
	if json.Unmarshal(raw, &sa) != nil {
		return nil, errors.New("not JSON")
	}
	if sa.Type != "service_account" || !fcmProjectID.MatchString(sa.ProjectID) || !strings.Contains(sa.ClientEmail, "@") {
		return nil, errors.New("expected type service_account with project_id and client_email")
	}
	if u, err := url.Parse(sa.TokenURI); err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return nil, errors.New("token_uri must be an https URL")
	}
	block, _ := pem.Decode([]byte(sa.PrivateKey))
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New("private_key is not a PEM PRIVATE KEY")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("private_key is not PKCS #8")
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok || key.N.BitLen() < fcmMinKeyBits {
		return nil, fmt.Errorf("private_key must be RSA of at least %d bits", fcmMinKeyBits)
	}
	return &FCMServiceAccount{ProjectID: sa.ProjectID, ClientEmail: sa.ClientEmail, TokenURI: sa.TokenURI, PrivateKey: key}, nil
}
