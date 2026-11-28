package llm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

const (
	// MaxUntrustedSchemaBytes bounds caller- or model-supplied JSON schemas.
	MaxUntrustedSchemaBytes = 64 << 10
	// MaxUntrustedSchemaDepth bounds JSON container nesting in untrusted schemas.
	MaxUntrustedSchemaDepth = 16
	// MaxRegistrySchemaBytes matches tool.MaxToolArgumentBytes so large valid
	// MCP or plugin tool schemas compile while still rejecting unbounded blobs.
	MaxRegistrySchemaBytes = 2 << 20
)

var (
	// ErrExternalSchemaRef reports that a JSON Schema tried to load an external
	// resource URL (file://, http://, https://, or any unregistered URI).
	ErrExternalSchemaRef = errors.New("external JSON schema references are disallowed")
	// ErrSchemaTooLarge reports that a JSON Schema exceeded its byte limit.
	ErrSchemaTooLarge = errors.New("JSON schema exceeds maximum byte size")
	// ErrSchemaTooDeep reports that an untrusted JSON Schema exceeded its nesting depth limit.
	ErrSchemaTooDeep = errors.New("JSON schema exceeds maximum nesting depth")
)

// NewClosedSchemaCompiler returns a Draft 2020-12 jsonschema compiler whose
// LoadURL hook rejects every external URL scheme (including file://, http://,
// and https://). Local in-document references (#/$defs/...) and the library's
// embedded standard meta-schemas continue to resolve without external I/O.
func NewClosedSchemaCompiler() *jsonschema.Compiler {
	c := jsonschema.NewCompiler()
	c.Draft = jsonschema.Draft2020
	c.LoadURL = func(rawURL string) (io.ReadCloser, error) {
		return nil, fmt.Errorf("%w: %s", ErrExternalSchemaRef, rawURL)
	}
	return c
}

// ValidateUntrustedJSONSchemaBounds enforces MaxUntrustedSchemaBytes and
// MaxUntrustedSchemaDepth iteratively without unbounded recursion.
func ValidateUntrustedJSONSchemaBounds(raw []byte) error {
	if len(raw) > MaxUntrustedSchemaBytes {
		return fmt.Errorf("%w: %d bytes exceeds %d", ErrSchemaTooLarge, len(raw), MaxUntrustedSchemaBytes)
	}
	return checkJSONNestingDepth(raw, MaxUntrustedSchemaDepth)
}

// ValidateRegistryJSONSchemaBounds enforces MaxRegistrySchemaBytes with no
// untrusted nesting-depth cap so valid deeply nested MCP tool schemas compile.
func ValidateRegistryJSONSchemaBounds(raw []byte) error {
	if len(raw) > MaxRegistrySchemaBytes {
		return fmt.Errorf("%w: %d bytes exceeds %d", ErrSchemaTooLarge, len(raw), MaxRegistrySchemaBytes)
	}
	return nil
}

// CompileUntrustedJSONSchema validates untrusted size and depth bounds and
// compiles raw with a closed Draft 2020-12 compiler.
func CompileUntrustedJSONSchema(uri string, raw []byte) (*jsonschema.Schema, error) {
	if err := ValidateUntrustedJSONSchemaBounds(raw); err != nil {
		return nil, err
	}
	return compileClosedJSONSchema(uri, raw)
}

// CompileRegistryJSONSchema validates the registry byte cap and compiles raw
// with a closed Draft 2020-12 compiler.
func CompileRegistryJSONSchema(uri string, raw []byte) (*jsonschema.Schema, error) {
	if err := ValidateRegistryJSONSchemaBounds(raw); err != nil {
		return nil, err
	}
	return compileClosedJSONSchema(uri, raw)
}

func compileClosedJSONSchema(uri string, raw []byte) (schema *jsonschema.Schema, err error) {
	defer func() {
		if r := recover(); r != nil {
			schema = nil
			err = fmt.Errorf("schema compilation panicked: %v", r)
		}
	}()

	c := NewClosedSchemaCompiler()
	if err := c.AddResource(uri, bytes.NewReader(raw)); err != nil {
		return nil, err
	}
	return c.Compile(uri)
}

func checkJSONNestingDepth(raw []byte, maxDepth int) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	depth := 0
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		d, ok := tok.(json.Delim)
		if !ok {
			continue
		}
		switch d {
		case '{', '[':
			depth++
			if depth > maxDepth {
				return fmt.Errorf("%w: depth exceeds %d", ErrSchemaTooDeep, maxDepth)
			}
		case '}', ']':
			depth--
		}
	}
}
