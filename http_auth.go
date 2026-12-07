package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	tokenEnv          = "UPLINK_HTTP_TOKEN"
	tokenFileEnv      = "UPLINK_HTTP_TOKEN_FILE"
	maxTokenBytes     = 4096
	noHTTPAuthWarning = "WARNING: Uplink HTTP authentication is disabled. Local processes can access every authorised project."
)

var bearerToken = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)

type httpAuth struct {
	enabled    bool
	digest     [sha256.Size]byte
	secretPath string
}

func loadHTTPAuth(transport string) (httpAuth, error) {
	if transport != "http" {
		return httpAuth{}, nil
	}

	token, fromEnv := os.LookupEnv(tokenEnv)
	file, fromFile := os.LookupEnv(tokenFileEnv)
	switch {
	case fromEnv && fromFile:
		return httpAuth{}, errors.New("set only one of UPLINK_HTTP_TOKEN and UPLINK_HTTP_TOKEN_FILE")
	case fromFile:
		data, path, err := readHTTPSecret(file)
		if err != nil {
			return httpAuth{}, err
		}

		return makeHTTPAuth(strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r"), path)

	case fromEnv:
		return makeHTTPAuth(token, "")
	default:
		return httpAuth{}, nil
	}
}

func makeHTTPAuth(token, path string) (httpAuth, error) {
	if len(token) > maxTokenBytes || !bearerToken.MatchString(token) {
		return httpAuth{}, errors.New("invalid HTTP bearer token format")
	}

	return httpAuth{enabled: true, digest: sha256.Sum256([]byte(token)), secretPath: path}, nil
}

func readHTTPSecret(name string) ([]byte, string, error) {
	badFile := errors.New("HTTP token file must be a private, user-owned regular file without links in a trusted directory")
	if !filepath.IsAbs(name) {
		return nil, "", errors.New("UPLINK_HTTP_TOKEN_FILE must be an absolute path")
	}

	path, err := localPath(name)
	if err != nil {
		return nil, "", badFile
	}

	dir, err := trustedParent(path)
	if err != nil {
		return nil, "", badFile
	}
	defer dir.Close()
	file, info, err := openBelow(dir, filepath.Base(path), false)
	if err != nil {
		return nil, "", badFile
	}
	defer file.Close()
	if !validConfigFile(info) {
		return nil, "", badFile
	}

	data, err := io.ReadAll(io.LimitReader(file, maxTokenBytes+3))
	if err != nil {
		return nil, "", errors.New("unable to read HTTP token file")
	}

	after, err := file.Stat()
	if err != nil || !validConfigFile(after) || configChangeTime(info) != configChangeTime(after) ||
		int64(len(data)) != info.Size() {

		return nil, "", errors.New("HTTP token file changed while being read or exceeds the size limit")
	}

	return data, path, nil
}

func (a httpAuth) permits(headers http.Header) bool {
	if !a.enabled {
		return true
	}

	values := headers.Values("Authorization")
	if len(values) != 1 {
		return false
	}

	scheme, token, found := strings.Cut(values[0], " ")
	token = strings.TrimLeft(token, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") || len(token) > maxTokenBytes {
		return false
	}

	got := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(got[:], a.digest[:]) == 1
}

func (a httpAuth) checkProjects(c config) error {
	if a.secretPath == "" {
		return nil
	}

	for _, project := range c.Projects {
		rel, err := filepath.Rel(normalized(project.Root), normalized(a.secretPath))
		if err == nil && filepath.IsLocal(rel) {
			return errors.New("HTTP token file must be outside all authorised project roots")
		}
	}

	return nil
}
