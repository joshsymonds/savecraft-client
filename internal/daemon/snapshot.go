package daemon

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

var errTooManySections = errors.New("more than 256 sections")
var errDataTooLarge = errors.New("section data exceeds 1 MiB")

const canonicalMagic = "magic"

const (
	maxSnapshotSections = 256
	maxSnapshotData     = 1 << 20
)

func canonicalGame(game string) string {
	switch game {
	case "mtg", "mtga":
		return canonicalMagic
	}
	return game
}

// Compare the parser's raw section data before allocating a Struct for
// every field. A spelling-only change may cause an extra full push.
func sectionDigest(section Section) [32]byte {
	digest := sha256.New()
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(section.Description)))
	digest.Write(size[:])
	digest.Write([]byte(section.Description))
	digest.Write(section.Data)
	var sum [32]byte
	digest.Sum(sum[:0])
	return sum
}

func validateSnapshot(state *GameState) error {
	if state.Sections == nil {
		return errors.New("missing sections")
	}
	if len(state.Sections) > maxSnapshotSections {
		return errTooManySections
	}
	total := 0
	for name, section := range state.Sections {
		if strings.TrimSpace(name) == "" || !utf8.ValidString(name) || !utf8.ValidString(section.Description) ||
			section.Data.Kind() != '{' {
			return errors.New("invalid section")
		}
		// JS measures UTF-8 JSON.stringify(data) after protobuf decoding.
		// RFC 8785 uses the same double precision and string escaping rules.
		// Property order cannot change byte count. Never mutate parser data.
		data := section.Data.Clone()
		if err := data.Canonicalize(jsontext.ReorderRawObjects(false)); err != nil {
			return fmt.Errorf("invalid section JSON: %w", err)
		}
		total += len(data)
		if total > maxSnapshotData {
			return errDataTooLarge
		}
	}
	return nil
}
