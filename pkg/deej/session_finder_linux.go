package deej

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os/exec"

	"github.com/jfreymuth/pulse/proto"
	"go.uber.org/zap"
)

// pwDumpNode is used to parse relevant fields from pw-dump JSON output
type pwDumpNode struct {
	ID   uint32 `json:"id"`
	Type string `json:"type"`
	Info struct {
		Props map[string]interface{} `json:"props"`
	} `json:"info"`
}

// PulseAudio subscription event bit masks
const (
	paEventFacilityMask         = 0x000F
	paEventFacilitySinkInput    = 0x0002
	paEventTypeMask             = 0x0030
	paEventTypeNew              = 0x0000
	paSubscriptionMaskSinkInput = 0x0004
)

type paSessionFinder struct {
	logger        *zap.SugaredLogger
	sessionLogger *zap.SugaredLogger

	client       *paClient
	conn         net.Conn
	newSessionCh chan struct{}

	// which device was default and since when, kept across refreshes for the
	// master and mic sessions rebuilt on each one
	defaultSink   defaultDeviceTracker
	defaultSource defaultDeviceTracker
}

func newSessionFinder(logger *zap.SugaredLogger) (SessionFinder, error) {
	client, conn, err := proto.Connect("")
	if err != nil {
		logger.Warnw("Failed to establish PulseAudio connection", "error", err)
		return nil, fmt.Errorf("establish PulseAudio connection: %w", err)
	}

	request := proto.SetClientName{
		Props: proto.PropList{
			"application.name": proto.PropListString("deej"),
		},
	}
	reply := proto.SetClientNameReply{}

	if err := client.Request(&request, &reply); err != nil {
		return nil, err
	}

	sf := &paSessionFinder{
		logger:        logger.Named("session_finder"),
		sessionLogger: logger.Named("sessions"),
		conn:          conn,
		newSessionCh:  make(chan struct{}, 1),
	}

	sf.client = newPAClient(client, sf.logger)

	// subscribe to sink input events so we're notified the moment a new audio
	// stream opens, rather than waiting for the next polling cycle. this runs on
	// the client's read loop, so it must never block
	client.Callback = func(msg interface{}) {

		// the library only reports a clean EOF here. other transport errors
		// surface through the next request, which paClient also watches
		if _, closed := msg.(*proto.ConnectionClosed); closed {
			sf.client.markLost(errors.New("connection closed by server"))
			return
		}

		event, ok := msg.(*proto.SubscribeEvent)
		if !ok {
			return
		}
		facility := event.Event & paEventFacilityMask
		eventType := event.Event & paEventTypeMask
		if facility == paEventFacilitySinkInput && eventType == paEventTypeNew {
			// non-blocking send: if a signal is already queued, no need to queue another
			select {
			case sf.newSessionCh <- struct{}{}:
			default:
			}
		}
	}

	if err := sf.client.Request(&proto.Subscribe{Mask: paSubscriptionMaskSinkInput}, nil); err != nil {
		sf.logger.Warnw("Failed to subscribe to PulseAudio events (non-fatal)", "error", err)
	}

	sf.logger.Debug("Created PA session finder instance")

	return sf, nil
}

func (sf *paSessionFinder) GetAllSessions() ([]Session, error) {

	// the master and mic sessions address whichever device is default at the
	// time of each request, so they need nothing looked up here
	sessions := []Session{
		newMasterSession(sf.sessionLogger, sf.client, &sf.defaultSink, true),
		newMasterSession(sf.sessionLogger, sf.client, &sf.defaultSource, false),
	}

	// enumerate sink inputs and add sessions along the way
	unnamed, err := sf.enumerateAndAddSessions(&sessions)
	if err != nil {
		sf.logger.Warnw("Failed to enumerate audio sessions", "error", err)
		return nil, fmt.Errorf("enumerate audio sessions: %w", err)
	}

	// native PipeWire apps show up as sink inputs too, just without a process
	// name, so ask PipeWire who the leftovers belong to
	if err := sf.enumeratePipeWireSessions(&sessions, unnamed); err != nil {
		sf.logger.Warnw("Failed to enumerate PipeWire sessions (non-fatal)", "error", err)
	}

	return sessions, nil
}

func (sf *paSessionFinder) enumeratePipeWireSessions(sessions *[]Session, unnamed map[uint32]byte) error {
	if len(unnamed) == 0 {
		return nil
	}

	out, err := exec.Command("pw-dump").Output()
	if err != nil {
		return fmt.Errorf("run pw-dump: %w", err)
	}

	var nodes []pwDumpNode
	if err := json.Unmarshal(out, &nodes); err != nil {
		return fmt.Errorf("parse pw-dump output: %w", err)
	}

	for index, name := range pipeWireStreamNames(nodes) {

		// not a leftover: PulseAudio named it already, or it opened after the
		// sink inputs were listed, in which case its own event triggers a refresh
		channels, ok := unnamed[index]
		if !ok {
			continue
		}

		sf.logger.Debugw("Found PipeWire-native audio session", "name", name, "sinkInputIndex", index)

		*sessions = append(*sessions, newPASession(sf.sessionLogger, sf.client, index, channels, name))
	}

	return nil
}

// pipeWireStreamNames maps the sink input index of every playback stream to the
// name of the app that owns it.
//
// The index is the node's object.serial, which is what pipewire-pulse uses for
// sink inputs. Never control a stream by its node id: ids are recycled at once,
// so when an app's beep ends and it starts recording, the recording can get the
// beep's id - and the watchdog then writes the slider's volume to the mic.
// Serials aren't reused, and SetSinkInputVolume only accepts playback streams.
func pipeWireStreamNames(nodes []pwDumpNode) map[uint32]string {

	// pass 1: build a clientID → process name map from PipeWire Client objects.
	// the app name lives on the Client, not on the stream Node itself.
	clientNames := make(map[uint32]string)
	for _, node := range nodes {
		if node.Type != "PipeWire:Interface:Client" {
			continue
		}
		props := node.Info.Props
		var name string
		if binary, ok := props["application.process.binary"].(string); ok && binary != "" {
			name = binary
		} else if appName, ok := props["application.name"].(string); ok && appName != "" {
			name = appName
		}
		if name != "" {
			clientNames[node.ID] = name
		}
	}

	// pass 2: find audio output stream Nodes and resolve their name via client.id
	streamNames := make(map[uint32]string)
	for _, node := range nodes {
		if node.Type != "PipeWire:Interface:Node" {
			continue
		}

		props := node.Info.Props

		if mclass, _ := props["media.class"].(string); mclass != "Stream/Output/Audio" {
			continue
		}

		serial, ok := props["object.serial"].(float64)
		if !ok {
			continue
		}

		// link the stream node back to its owning client to get the app name
		clientID, ok := props["client.id"].(float64)
		if !ok {
			continue
		}

		if name, ok := clientNames[uint32(clientID)]; ok {
			streamNames[uint32(serial)] = name
		}
	}

	return streamNames
}

func (sf *paSessionFinder) NewSessionChannel() <-chan struct{} {
	return sf.newSessionCh
}

func (sf *paSessionFinder) ConnectionLost() <-chan struct{} {
	return sf.client.lost
}

func (sf *paSessionFinder) Release() error {
	if err := sf.conn.Close(); err != nil {
		sf.logger.Warnw("Failed to close PulseAudio connection", "error", err)
		return fmt.Errorf("close PulseAudio connection: %w", err)
	}

	sf.logger.Debug("Released PA session finder instance")

	return nil
}

// enumerateAndAddSessions adds a session for every sink input that carries a
// process name, and returns the channel count of those that don't, by index
func (sf *paSessionFinder) enumerateAndAddSessions(sessions *[]Session) (map[uint32]byte, error) {
	request := proto.GetSinkInputInfoList{}
	reply := proto.GetSinkInputInfoListReply{}

	if err := sf.client.Request(&request, &reply); err != nil {
		sf.logger.Warnw("Failed to get sink input list", "error", err)
		return nil, fmt.Errorf("get sink input list: %w", err)
	}

	unnamed := make(map[uint32]byte)

	for _, info := range reply {
		name, ok := info.Properties["application.process.binary"]

		if !ok {
			unnamed[info.SinkInputIndex] = info.Channels
			continue
		}

		// create the deej session object
		newSession := newPASession(sf.sessionLogger, sf.client, info.SinkInputIndex, info.Channels, name.String())

		// add it to our slice
		*sessions = append(*sessions, newSession)

	}

	return unnamed, nil
}
