export type CallStatus = "starting" | "ringing" | "connected" | "ended";

export type CallSummary = {
  sessionId: string;
  callId: string;
  owner: string | null;
  direction: "outbound" | "inbound";
  peer: string;
  /** Unverified phone number the offer claimed for a @lid peer. */
  peerPhone?: string;
  startedAt: number;
  status: CallStatus;
};

export type IncomingPayload = {
  sessionId: string;
  callId: string;
  peer: string;
  /** Unverified phone number the offer claimed for a @lid peer. */
  peerPhone?: string;
  offeredAt: number;
};
