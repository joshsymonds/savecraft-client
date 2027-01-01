package svcmgr

import (
	"bufio"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/joshsymonds/savecraft-client/internal/signing"
)

// Cleanup budgets only. A larger cache is left in place, not loaded into
// memory to decide ownership. The header budget includes the terminating LF.
const (
	cleanupPayloadBytes = 64 << 20
	cleanupHeaderBytes  = 64 << 10
)

type pluginHeader struct {
	Version   string         `json:"version"`
	SHA256    string         `json:"sha256"`
	Signature []byte         `json:"signature"`
	Contract  pluginContract `json:"contract,omitzero"`
	Manifest  *struct {
		Body      []byte `json:"body"`
		Signature []byte `json:"signature"`
	} `json:"manifest,omitempty"`
}

// Only recognize the input selection fields written by the plugin manager.
// They are unsigned and never used to locate files during removal.
type pluginContract struct {
	Unit        string   `json:"unit,omitempty"`
	Members     []string `json:"members,omitempty"`
	ExcludeDirs []string `json:"exclude_dirs,omitempty"` //nolint:tagliatelle // Cache wire format.
}

func decodePluginHeader(line []byte) (pluginHeader, bool) {
	// The writer omits absent fields. JSON null would otherwise silently
	// decode to the same zero values as an omitted contract or file unit.
	rejectNull := json.UnmarshalFromFunc(func(dec *jsontext.Decoder, _ any) error {
		if dec.PeekKind() == 'n' {
			return errors.New("unexpected null in plugin cache header")
		}
		return json.SkipFunc
	})
	var header pluginHeader
	err := json.Unmarshal(line, &header, json.RejectUnknownMembers(true), json.WithUnmarshalers(rejectNull))
	if err != nil || len(header.Signature) != ed25519.SignatureSize {
		return pluginHeader{}, false
	}
	switch header.Contract.Unit {
	case "", "file", "directory":
		return header, true
	default:
		return pluginHeader{}, false
	}
}

func (header pluginHeader) authentic(key ed25519.PublicKey, payload []byte) bool {
	return len(payload) > 0 && strings.TrimSpace(header.Version) != "" &&
		header.SHA256 == fmt.Sprintf("%x", sha256.Sum256(payload)) &&
		signing.Verify(key, payload, header.Signature) == nil
}

// Flat files can survive migration. Neither format establishes ownership
// of the other or of any staging files in the same directory.
func signedPluginFiles(game string, key ed25519.PublicKey) ([]removalFile, bool, error) {
	files, skipped, err := flatPluginFiles(game, key)
	if err != nil {
		return nil, false, err
	}
	generation, err := inspectFile(filepath.Join(game, "parser.cache"))
	if errors.Is(err, errNonRegular) {
		return files, true, nil
	}
	if err != nil || generation.info == nil {
		return files, skipped, err
	}
	size := generation.info.Size()
	if size > cleanupPayloadBytes+cleanupHeaderBytes {
		return files, true, nil
	}
	file, err := generation.open()
	if err != nil {
		return nil, false, err
	}
	defer file.Close()
	valid, err := verifyGeneration(file, size, cleanupPayloadBytes, key)
	if err != nil {
		return nil, false, err
	}
	if !valid {
		return files, true, nil
	}
	return append(files, generation), skipped, nil
}

func verifyGeneration(src io.Reader, size, bodyLimit int64, key ed25519.PublicKey) (bool, error) {
	input := bufio.NewReaderSize(io.LimitReader(src, size), cleanupHeaderBytes)
	line, err := input.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) || errors.Is(err, io.EOF) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read plugin header: %w", err)
	}
	bodySize := size - int64(len(line))
	if bodySize <= 0 || bodySize > bodyLimit {
		return false, nil
	}
	// A malformed cache is not evidence of ownership. Preserve it.
	header, ok := decodePluginHeader(line)
	if !ok {
		return false, nil
	}
	payload := make([]byte, bodySize)
	if _, readErr := io.ReadFull(input, payload); readErr != nil {
		return false, fmt.Errorf("read cached parser: %w", readErr)
	}
	return header.authentic(key, payload), nil
}

// The flat version file is unsigned. Only recognize the release and staging
// formats from scripts/release-plugin.sh and .github/actions/compute-version,
// including the legacy cache writer's final LF. Preserve other flat sets.
var flatVersion = regexp.MustCompile(`^([0-9]{1,18}(\.[0-9]{1,18})*|0\.0\.0-dev\.[0-9]+\.[0-9a-f]{7})\n$`)

var flatDigest = regexp.MustCompile(`^[0-9a-f]{64}\n?$`)

func flatPluginFiles(game string, key ed25519.PublicKey) ([]removalFile, bool, error) {
	var files []removalFile
	for _, part := range []struct {
		name       string
		min, limit int64
	}{
		{"parser.wasm", 1, cleanupPayloadBytes},
		{"parser.wasm.sig", ed25519.SignatureSize, ed25519.SignatureSize},
		{"version.txt", 2, cleanupHeaderBytes},
		{"sha256.txt", sha256.Size * 2, sha256.Size*2 + 1},
	} {
		file, err := inspectFile(filepath.Join(game, part.name))
		if errors.Is(err, errNonRegular) {
			return nil, true, nil
		}
		if err != nil {
			return nil, false, err
		}
		if file.info == nil {
			return nil, len(files) != 0, nil
		}
		if size := file.info.Size(); size < part.min || size > part.limit {
			return nil, true, nil
		}
		files = append(files, file)
	}
	// Reject malformed sidecars before opening the potentially large parser.
	version, err := files[2].read()
	if err != nil {
		return nil, false, err
	}
	if !flatVersion.Match(version) {
		return nil, true, nil
	}
	digest, err := files[3].read()
	if err != nil {
		return nil, false, err
	}
	if !flatDigest.Match(digest) {
		return nil, true, nil
	}
	signature, err := files[1].read()
	if err != nil {
		return nil, false, err
	}
	payload, err := files[0].read()
	if err != nil {
		return nil, false, err
	}
	header := pluginHeader{
		Signature: signature,
		Version:   strings.TrimSuffix(string(version), "\n"),
		SHA256:    strings.TrimSuffix(string(digest), "\n"),
	}
	if !header.authentic(key, payload) {
		return nil, true, nil
	}
	return files, false, nil
}
