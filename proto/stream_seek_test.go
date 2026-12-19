package proto

import (
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func TestControlRequestSeekIDSurvivesWireRoundTrip(t *testing.T) {
	field := (&ControlRequest{}).ProtoReflect().Descriptor().Fields().ByName("seek_id")
	if field == nil || field.Number() != protoreflect.FieldNumber(4) {
		t.Fatalf("seek_id descriptor = %v, want field number 4", field)
	}

	want := &ControlRequest{
		TargetId:    "preview",
		Action:      ControlRequest_SEEK,
		SeekSeconds: 133.25,
		SeekId:      42,
	}

	data, err := proto.Marshal(want)
	if err != nil {
		t.Fatalf("marshal control request: %v", err)
	}

	var got ControlRequest
	if err := proto.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal control request: %v", err)
	}
	if got.GetSeekId() != want.GetSeekId() {
		t.Fatalf("seek id = %d, want %d", got.GetSeekId(), want.GetSeekId())
	}
	if got.GetSeekSeconds() != want.GetSeekSeconds() || got.GetAction() != want.GetAction() {
		t.Fatalf("control request fields changed across wire round trip: got %+v, want %+v", got, want)
	}
}
