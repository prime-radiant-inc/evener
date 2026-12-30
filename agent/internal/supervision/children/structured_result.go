package children

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"

	"github.com/santhosh-tekuri/jsonschema/v5"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/llm"
)

const (
	structuredResultReasonSchemaValidationFailed = "schema_validation_failed"
	structuredResultReasonSchemaResultMissing    = "schema_result_missing"
	structuredResultReasonSchemaResultTooLarge   = "schema_result_too_large"
	structuredResultReasonSchemaCaptureFailed    = "schema_capture_failed"
)

// CaptureStructuredResult records a communicated value on the terminal packet.
// Presence distinguishes explicit JSON null from a missing result.
func CaptureStructuredResult(packet *delegatestore.TerminalPacket, resultSchema json.RawMessage, value any, present bool) {
	if packet == nil {
		return
	}
	if !present {
		if len(resultSchema) != 0 {
			valid := false
			packet.StructuredResultValid = &valid
			packet.StructuredResultReason = structuredResultReasonSchemaResultMissing
		}
		return
	}
	raw, err := json.Marshal(value)
	valid := false
	packet.StructuredResultValid = &valid
	if err != nil {
		packet.StructuredResultReason = structuredResultReasonSchemaCaptureFailed
		return
	}
	if len(raw) > delegatestore.MaxTerminalStructuredResultBytes {
		packet.StructuredResultReason = structuredResultReasonSchemaResultTooLarge
		return
	}
	packet.StructuredResult = append(json.RawMessage(nil), raw...)
	valid = true
	if len(resultSchema) == 0 {
		packet.StructuredResultSource = delegatestore.StructuredResultSourceDefaultEnvelope
		return
	}
	packet.StructuredResultSource = delegatestore.StructuredResultSourceSchema
	// Both the schema bounds and the communicated value can exceed float64 precision.
	decodeExactJSON := func(data []byte, into any) error {
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		return decoder.Decode(into)
	}
	var schemaValue, structuredValue any
	if decodeExactJSON(resultSchema, &schemaValue) != nil ||
		decodeExactJSON(raw, &structuredValue) != nil ||
		validateStructuredResult(structuredValue, schemaValue) != nil {
		valid = false
		packet.StructuredResultReason = structuredResultReasonSchemaValidationFailed
	}
}

func validateStructuredResult(value any, resultSchema any) error {
	return validateStructuredResultWithAddResource(value, resultSchema, (*jsonschema.Compiler).AddResource)
}

func validateStructuredResultWithAddResource(value any, resultSchema any, addResource func(*jsonschema.Compiler, string, io.Reader) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("schema validation panicked: %v", r)
		}
	}()

	b, err := json.Marshal(resultSchema)
	if err != nil {
		return err
	}
	c := llm.NewClosedSchemaCompiler()
	const schemaURI = "urn:evener:delegate-result-schema"
	if err := addResource(c, schemaURI, bytes.NewReader(b)); err != nil {
		return err
	}
	compiled, err := c.Compile(schemaURI)
	if err != nil {
		return err
	}
	return compiled.Validate(value)
}
