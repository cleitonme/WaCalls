package main

import (
	"context"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

type fakeLIDStore struct {
	pnForLID map[string]types.JID
}

func (f fakeLIDStore) PutManyLIDMappings(context.Context, []store.LIDMapping) error { return nil }
func (f fakeLIDStore) PutLIDMapping(context.Context, types.JID, types.JID) error    { return nil }
func (f fakeLIDStore) GetPNForLID(_ context.Context, lid types.JID) (types.JID, error) {
	if pn, ok := f.pnForLID[lid.ToNonAD().String()]; ok {
		return pn, nil
	}
	return types.JID{}, nil
}
func (f fakeLIDStore) GetLIDForPN(context.Context, types.JID) (types.JID, error) {
	return types.JID{}, nil
}
func (f fakeLIDStore) GetManyLIDsForPNs(context.Context, []types.JID) (map[types.JID]types.JID, error) {
	return nil, nil
}

func TestClaimedPhone(t *testing.T) {
	lid := types.NewJID("77770000", types.HiddenUserServer)
	pn := types.NewJID("5511999998888", types.DefaultUserServer)

	if got := claimedPhone(lid, "5521988887777@s.whatsapp.net"); got != "5521988887777@s.whatsapp.net" {
		t.Fatalf("an unresolved @lid with caller_pn should report it, got %q", got)
	}
	if got := claimedPhone(lid, "5521988887777:3@s.whatsapp.net"); got != "5521988887777@s.whatsapp.net" {
		t.Fatalf("the device suffix is dropped, got %q", got)
	}
	if got := claimedPhone(pn, "5521988887777@s.whatsapp.net"); got != "" {
		t.Fatalf("a resolved phone-number peer needs no claim, got %q", got)
	}
	for _, bad := range []string{"", "123@lid", "not a jid@@"} {
		if got := claimedPhone(lid, bad); got != "" {
			t.Fatalf("caller_pn %q is not a phone-number JID and must be ignored, got %q", bad, got)
		}
	}
}

func TestResolvePeerJID(t *testing.T) {
	ctx := context.Background()

	lid := types.NewADJID("77770000", 0, 28)
	lid.Server = types.HiddenUserServer
	pn := types.NewJID("5521988887777", types.DefaultUserServer)

	withMapping := &whatsmeow.Client{Store: &store.Device{LIDs: fakeLIDStore{
		pnForLID: map[string]types.JID{lid.ToNonAD().String(): pn},
	}}}
	if got := resolvePeerJID(ctx, withMapping, lid); got.String() != pn.String() {
		t.Fatalf("a stored LID mapping should resolve to the PN, got %q", got.String())
	}

	noMapping := &whatsmeow.Client{Store: &store.Device{LIDs: fakeLIDStore{}}}
	if got := resolvePeerJID(ctx, noMapping, lid); got.String() != lid.String() {
		t.Fatalf("without a mapping the @lid must be kept, got %q", got.String())
	}

	if got := resolvePeerJID(ctx, nil, pn); got.String() != pn.String() {
		t.Fatalf("a phone-number peer passes through unchanged, got %q", got.String())
	}
}
