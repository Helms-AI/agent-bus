package natsutil

// HeaderRPCTimeoutMS carries the milliseconds a client will still wait for the
// authority's reply. A duration avoids comparing clocks on two machines.
const HeaderRPCTimeoutMS = "Agent-Bus-Timeout-Ms"
