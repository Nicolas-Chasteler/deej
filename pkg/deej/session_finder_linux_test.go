package deej

import (
	"encoding/json"
	"reflect"
	"testing"
)

// a beep has ended and its app's recording stream now holds the recycled node
// id 166. only real playback streams may be listed, and by serial, not id
func TestPipeWireStreamNamesUsesSerialsOfPlaybackStreams(t *testing.T) {
	const dump = `[
		{"id": 40, "type": "PipeWire:Interface:Client", "info": {"props": {"application.name": "PipeWire ALSA [voxtype-vulkan]", "application.process.binary": "voxtype-vulkan"}}},
		{"id": 41, "type": "PipeWire:Interface:Client", "info": {"props": {"application.name": "spotify"}}},
		{"id": 166, "type": "PipeWire:Interface:Node", "info": {"props": {"media.class": "Stream/Input/Audio", "object.serial": 26060, "client.id": 40}}},
		{"id": 167, "type": "PipeWire:Interface:Node", "info": {"props": {"media.class": "Stream/Output/Audio", "object.serial": 26061, "client.id": 40}}},
		{"id": 168, "type": "PipeWire:Interface:Node", "info": {"props": {"media.class": "Stream/Output/Audio", "object.serial": 26062, "client.id": 41}}},
		{"id": 169, "type": "PipeWire:Interface:Node", "info": {"props": {"media.class": "Stream/Output/Audio", "object.serial": 26063, "client.id": 99}}},
		{"id": 170, "type": "PipeWire:Interface:Node", "info": {"props": {"media.class": "Stream/Output/Audio", "client.id": 41}}}
	]`

	var nodes []pwDumpNode
	if err := json.Unmarshal([]byte(dump), &nodes); err != nil {
		t.Fatal(err)
	}

	got := pipeWireStreamNames(nodes)
	want := map[uint32]string{26061: "voxtype-vulkan", 26062: "spotify"}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
