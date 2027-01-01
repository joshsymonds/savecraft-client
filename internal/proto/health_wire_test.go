package proto_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

func heartbeat(health *pb.SourceHealth) *pb.Message {
	return &pb.Message{Payload: &pb.Message_SourceHeartbeat{
		SourceHeartbeat: &pb.SourceHeartbeat{Health: health},
	}}
}

// Reproduce the pre-health decoder with an empty SourceHeartbeat. Discard
// unknown fields as a peer that only consumes the keepalive would do.
func checkLegacyHeartbeat(t *testing.T, frame []byte) {
	t.Helper()
	file := protodesc.ToFileDescriptorProto(pb.File_savecraft_v1_protocol_proto)
	for _, msg := range file.MessageType {
		if msg.GetName() == "SourceHeartbeat" {
			msg.Field = nil
		}
	}
	legacy, err := protodesc.NewFile(file, protoregistry.GlobalFiles)
	if err != nil {
		t.Fatal(err)
	}
	msg := dynamicpb.NewMessage(legacy.Messages().ByName("Message"))
	if err := (proto.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(frame, msg); err != nil {
		t.Fatal(err)
	}
	got, err := proto.Marshal(msg)
	if err != nil || !bytes.Equal(got, []byte{0x1a, 0x00}) {
		t.Fatalf("legacy peer got %x, want empty heartbeat (1a00), err %v", got, err)
	}
}

// Uncompressed Message frames shared with other bindings. Comparing complete
// messages also checks that absent values stay absent alongside explicit zeros.
func TestHealthWireVectors(t *testing.T) {
	raw, err := os.ReadFile("../../proto/savecraft/v1/testdata/health.json")
	if err != nil {
		t.Fatal(err)
	}
	var frames map[string]string
	if err := json.Unmarshal(raw, &frames); err != nil {
		t.Fatal(err)
	}

	version := proto.String("2.5.5")
	windowsMarker := []byte{16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31}
	want := map[string]*pb.Message{
		"legacyHeartbeat": heartbeat(nil),
		"legacyUpdate": {Payload: &pb.Message_SourceUpdateAvailable{
			SourceUpdateAvailable: &pb.SourceUpdateAvailable{
				Version:      *version,
				Url:          "daemon",
				SignatureUrl: "daemon.sig",
				Sha256:       strings.Repeat("a", 64),
			},
		}},
		"linux": heartbeat(&pb.SourceHealth{
			ResetMarker:           []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
			ReportSequence:        proto.Uint64(1),
			DaemonVersion:         version,
			Plugins:               []*pb.HealthPlugin{{GameId: proto.String("d2r"), Version: proto.String("1.2.3")}},
			Os:                    pb.HealthOS_HEALTH_OS_LINUX.Enum(),
			Arch:                  pb.HealthArch_HEALTH_ARCH_ARM64.Enum(),
			UptimeSeconds:         proto.Uint64(300),
			ResidentMemoryBytes:   proto.Uint64(5 << 30),
			WatchState:            pb.HealthWatchState_HEALTH_WATCH_STATE_ACTIVE.Enum(),
			WatchedGames:          proto.Uint32(1),
			PendingWork:           proto.Uint32(0),
			ConfirmedUploadsTotal: proto.Uint64(0),
			ReconnectsTotal:       proto.Uint64(0),
		}),
		"windows": heartbeat(&pb.SourceHealth{
			ResetMarker:             windowsMarker,
			ReportSequence:          proto.Uint64(7),
			DaemonVersion:           version,
			TrayVersion:             proto.String("2.5.4"),
			Os:                      pb.HealthOS_HEALTH_OS_WINDOWS.Enum(),
			Arch:                    pb.HealthArch_HEALTH_ARCH_AMD64.Enum(),
			UptimeSeconds:           proto.Uint64(4321),
			WatchState:              pb.HealthWatchState_HEALTH_WATCH_STATE_DEGRADED.Enum(),
			PendingWork:             proto.Uint32(3),
			OldestPendingAgeSeconds: proto.Uint64(90),
			Outcomes: []*pb.HealthOutcome{
				{
					Category:      pb.HealthCategory_HEALTH_CATEGORY_UPLOAD_RETRYABLE.Enum(),
					RetriesTotal:  proto.Uint64(0),
					FailuresTotal: proto.Uint64(2),
				},
				{
					Category:      pb.HealthCategory_HEALTH_CATEGORY_UPDATE_VERIFY.Enum(),
					FailuresTotal: proto.Uint64(1),
				},
			},
			ConfirmedUploadsTotal: proto.Uint64(1<<53 + 1),
			ReconnectsTotal:       proto.Uint64(1),
			DaemonUpdate: &pb.HealthUpdate{
				TargetVersion: version,
				Stage:         pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_RECONNECTED.Enum(),
			},
			TrayUpdate: &pb.HealthUpdate{
				TargetVersion:   version,
				Stage:           pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_FAILED.Enum(),
				FailureCategory: pb.HealthCategory_HEALTH_CATEGORY_UPDATE_VERIFY.Enum(),
			},
			RetryingWork: proto.Uint32(1),
			FailedWork:   proto.Uint32(2),
		}),
		"futureEnum": heartbeat(&pb.SourceHealth{
			ResetMarker:           windowsMarker,
			ReportSequence:        proto.Uint64(8),
			WatchState:            pb.HealthWatchState(99).Enum(),
			ConfirmedUploadsTotal: proto.Uint64(1<<53 + 2),
		}),
	}
	for name, expected := range want {
		t.Run(name, func(t *testing.T) {
			frame, err := hex.DecodeString(frames[name])
			if err != nil {
				t.Fatal(err)
			}
			var got pb.Message
			if err := proto.Unmarshal(frame, &got); err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(&got, expected) {
				t.Fatalf("got %v, want %v", &got, expected)
			}
			if expected.GetSourceHeartbeat() != nil {
				out, err := proto.Marshal(expected)
				if err != nil {
					t.Fatal(err)
				}
				checkLegacyHeartbeat(t, out)
			}
		})
	}
}

func TestHealthFrameBudget(t *testing.T) {
	// Reserve space for all 16 category slots, including future expansion.
	version := proto.String(strings.Repeat("1", 18) + "." + strings.Repeat("2", 13))
	count := proto.Uint32(math.MaxUint32)
	total := proto.Uint64(math.MaxUint64)
	update := &pb.HealthUpdate{
		TargetVersion:   version,
		Stage:           pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_FAILED.Enum(),
		FailureCategory: pb.HealthCategory_HEALTH_CATEGORY_UPDATE_INSTALL.Enum(),
	}
	health := &pb.SourceHealth{
		ResetMarker:             make([]byte, 16),
		ReportSequence:          total,
		DaemonVersion:           version,
		TrayVersion:             version,
		Os:                      pb.HealthOS_HEALTH_OS_WINDOWS.Enum(),
		Arch:                    pb.HealthArch_HEALTH_ARCH_AMD64.Enum(),
		UptimeSeconds:           total,
		ResidentMemoryBytes:     total,
		WatchState:              pb.HealthWatchState_HEALTH_WATCH_STATE_DEGRADED.Enum(),
		WatchedGames:            count,
		PendingWork:             count,
		OldestPendingAgeSeconds: total,
		RetryingWork:            count,
		FailedWork:              count,
		ConfirmedUploadsTotal:   total,
		ReconnectsTotal:         total,
		DaemonUpdate:            update,
		TrayUpdate:              update,
	}
	for i := range 32 {
		health.Plugins = append(health.Plugins, &pb.HealthPlugin{
			GameId:  proto.String(fmt.Sprintf("game%028d", i)),
			Version: version,
		})
	}
	for i := 1; i <= 16; i++ {
		health.Outcomes = append(health.Outcomes, &pb.HealthOutcome{
			Category:      pb.HealthCategory(i).Enum(),
			RetriesTotal:  total,
			FailuresTotal: total,
		})
	}
	size := proto.Size(heartbeat(health))
	t.Logf("full health heartbeat uses %d of 4096 bytes", size)
	if size > 4096 {
		t.Fatalf("full health heartbeat needs %d bytes, exceeds 4096", size)
	}
}
