package call

import (
	"context"
	"testing"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

// fakeSock satisfies core.VoipSocket for signaling-only tests: it decodes no
// call key and drops every node, which is all HandleCallOffer needs.
type fakeSock struct{}

func (fakeSock) OwnPN() types.JID { return types.NewJID("1000", types.DefaultUserServer) }
func (fakeSock) OwnLID() types.JID {
	return types.NewJID("2000", types.HiddenUserServer)
}
func (fakeSock) AccountDeviceIdentityNode() (waBinary.Node, bool) { return waBinary.Node{}, false }
func (fakeSock) SendNode(context.Context, waBinary.Node) error    { return nil }
func (fakeSock) Query(context.Context, waBinary.Node) (*waBinary.Node, error) {
	return nil, nil
}
func (fakeSock) GetUSyncDevices(context.Context, []types.JID) ([]types.JID, error) {
	return nil, nil
}
func (fakeSock) AssertSessions(context.Context, []types.JID, bool) error { return nil }
func (fakeSock) CreateParticipantNodes(context.Context, []types.JID, []byte, waBinary.Attrs) ([]waBinary.Node, bool, error) {
	return nil, false, nil
}
func (fakeSock) DecryptCallKey(context.Context, types.JID, *waBinary.Node) ([]byte, error) {
	return nil, nil
}
func (fakeSock) GetTCToken(context.Context, types.JID) ([]byte, error) { return nil, nil }
func (fakeSock) ResolveLIDForPN(_ context.Context, pn types.JID) types.JID {
	return pn
}

func TestHandleOfferCallerPnReachesCall(t *testing.T) {
	m := NewCallManager(fakeSock{}, nil)

	lid := types.NewJID("62440234549366", types.HiddenUserServer)
	inner := waBinary.Node{
		Tag: "offer",
		Attrs: waBinary.Attrs{
			"call-id":      "CALL2",
			"call-creator": lid.String(),
			"caller_pn":    "5511999998888@s.whatsapp.net",
		},
	}
	node := &waBinary.Node{
		Tag:     "call",
		Attrs:   waBinary.Attrs{"from": lid.String()},
		Content: []waBinary.Node{inner},
	}

	if !m.HandleCallOffer(context.Background(), node, lid) {
		t.Fatal("offer must be handled")
	}
	call := m.CurrentCall()
	if call == nil {
		t.Fatal("offer must register a call")
	}
	if got := call.CallerPn; got != "5511999998888@s.whatsapp.net" {
		t.Fatalf("CallerPn = %q, want the offer's caller_pn", got)
	}
}
