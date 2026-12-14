package bus

import (
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/spi"
)

func TestADEMessagingAdapterRoomTopics(t *testing.T) {
	for _, transport := range []string{"local", "jetstream"} {
		t.Run(transport, func(t *testing.T) {
			owner := conversationPeerFactory(t, transport == "jetstream")("owner")
			bc, err := owner.openContext(t.Context(), false)
			if err != nil {
				t.Fatal(err)
			}
			defer bc.Close()

			subject, blank := "Review findings", ""
			private := false
			inputs := []adapters.CreateRoomInput{
				{Name: "review", Subject: &subject, Purpose: "Project discussion"},
				{Name: "empty", Subject: &blank, Purpose: "Open discussion"},
				{Name: "general", Purpose: "General discussion"},
			}
			for _, input := range inputs {
				if _, err := bc.Router.Rooms.Create(t.Context(), input, &private); err != nil {
					t.Fatal(err)
				}
			}
			got := adeDirectoryCall[spi.MessagingRoomsResult](t, owner, "rooms", spi.MessagingRoomsParams{})
			want := map[string]string{"review": subject, "empty": "Open discussion", "general": "General discussion"}
			for _, room := range got.Rooms {
				expected, ok := want[room.ID]
				if !ok || room.Topic == nil {
					t.Fatalf("unexpected room or missing topic for %q", room.ID)
				}
				if *room.Topic != expected {
					t.Errorf("room %q topic = %q, want %q", room.ID, *room.Topic, expected)
				}
				delete(want, room.ID)
			}
			if len(want) != 0 {
				t.Fatalf("missing rooms %v", want)
			}
		})
	}
}
