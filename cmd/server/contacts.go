package main

import (
	"context"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

// resolvePeerJID turns a caller's @lid into the phone-number JID the LID store
// already knows for it. The mapping is trusted (learned from real traffic) and
// is what peer identity is based on. When the store has no mapping (common for
// a first-time caller) the @lid is returned unchanged.
func resolvePeerJID(ctx context.Context, cli *whatsmeow.Client, raw types.JID) types.JID {
	if raw.Server != types.HiddenUserServer {
		return raw
	}
	if cli != nil && cli.Store != nil && cli.Store.LIDs != nil {
		if pn, err := cli.Store.LIDs.GetPNForLID(ctx, raw.ToNonAD()); err == nil && !pn.IsEmpty() {
			return pn
		}
	}
	return raw
}

// claimedPhone is the phone-number JID an incoming offer says a @lid caller has
// (its caller_pn), for a caller the LID store cannot resolve. It is not verified,
// so it never replaces the peer: it is reported in a separate field, and it is
// not used for name or photo lookups, history or the LID store (a stored LID-PN
// pair would also steer later outbound calls to that number).
func claimedPhone(peer types.JID, callerPn string) string {
	if peer.Server != types.HiddenUserServer || callerPn == "" {
		return ""
	}
	pn, err := types.ParseJID(callerPn)
	if err != nil || pn.Server != types.DefaultUserServer || pn.User == "" {
		return ""
	}
	return pn.ToNonAD().String()
}
