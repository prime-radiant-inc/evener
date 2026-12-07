package codemodewire

import (
	"bytes"
	"testing"
)

// FuzzFrameCodecRoundTrip exercises bounded NDJSON frame reading, typed
// payload decoding, and round-trip re-encoding across arbitrary byte streams.
func FuzzFrameCodecRoundTrip(f *testing.F) {
	f.Add([]byte("{\"type\":\"init\",\"worker_epoch\":1,\"payload\":{\"protocol_version\":1,\"build_id\":\"dev\"}}\n"))
	f.Add([]byte("{\"type\":\"eval_cell\",\"cell_gen\":2,\"req_id\":\"r1\",\"payload\":{\"code\":\"return 1\"}}\n"))
	f.Add([]byte("{\"type\":\"host_call\",\"cell_gen\":2,\"req_id\":\"r2\",\"payload\":{\"method\":\"tools.read_file\"}}\n"))
	f.Add([]byte("{\"type\":\"cell_done\",\"cell_gen\":2,\"payload\":{\"ok\":true}}\n"))
	f.Add([]byte("not json\n"))
	f.Add([]byte(""))

	f.Fuzz(func(t *testing.T, raw []byte) {
		const maxBytes = 4096
		fr := NewFrameReader(bytes.NewReader(raw), maxBytes)
		frame, err := fr.ReadFrame()
		if err != nil {
			return
		}

		// DecodePayload must never panic on any frame type.
		var (
			initP InitPayload
			evalP EvalCellPayload
			callP HostCallPayload
			respP HostResponsePayload
			doneP CellDonePayload
		)
		_ = DecodePayload(frame, &initP)
		_ = DecodePayload(frame, &evalP)
		_ = DecodePayload(frame, &callP)
		_ = DecodePayload(frame, &respP)
		_ = DecodePayload(frame, &doneP)

		var buf bytes.Buffer
		if err := WriteFrame(&buf, frame); err != nil {
			return
		}
		got, err := NewFrameReader(&buf, MaxFrameBytes).ReadFrame()
		if err != nil {
			t.Fatalf("round-trip ReadFrame failed after WriteFrame: %v", err)
		}
		if got.Type != frame.Type || got.WorkerEpoch != frame.WorkerEpoch || got.CellGen != frame.CellGen || got.ReqID != frame.ReqID {
			t.Fatalf("round-trip envelope drift: got %+v, want %+v", got, frame)
		}
	})
}
