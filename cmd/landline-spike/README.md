# landline-spike (Phase 0)

Prototype for the landline plan in `calling-agent-global/reports/LOCAL_INTEGRATION.md` §7 and §13.
It is a **separate binary** with its own systemd unit, port and test extension. It shares no process, port or
config with `buildstart-calling-agent.service` and does not change any existing engine file.

Code: `internal/landline/{sip,rtc,g711,audio}` (new packages; nothing in `cmd/server` imports them).

## What it proves
- REGISTER to `pbx01.cloudtelecom.lk` over WSS with digest auth, refresh at 80% of expiry, un-REGISTER on SIGTERM.
- Inbound call: 100/180/200, ACK, DTLS-SRTP + ICE media with Pion, G.711 both ways.
- Outbound call to `+94…` (anything else refused before dialling), 407 auth, CANCEL, busy/no-answer/invalid mapping.
- Line full: `486 Busy Here`. Not accepting (`SPIKE_ACCEPTING=false`): rings, never answers (D18).
- Watchdog: max duration, 30 s without RTP ends the call (`media_lost`). Every handler has `recover()`.
- `SPIKE_MODE=gemini`: the unchanged `agent.GeminiLiveAgent` on the line (8 kHz <-> 16 kHz in the landline module).

## Run
```
# /etc/landline-spike.env (chmod 600). Never pass the password on the command line.
LANDLINE_EXTENSION=<test extension>
LANDLINE_PASSWORD=<test extension password>
SPIKE_MODE=tone            # tone | echo | gemini
SPIKE_UDP_PORT_MIN=40000
SPIKE_UDP_PORT_MAX=40100
SPIKE_HTTP_ADDR=127.0.0.1:8099
LANDLINE_ICE_INTERFACES=eth0   # production host: never offer docker bridge addresses
# LANDLINE_OFFER_SETUP=active  # DTLS role on outbound calls (active | actpass)
# SPIKE_SIP_TRACE=true         # SIP start lines + SDP media lines, no auth headers
# GEMINI_API_KEY=...       # only for SPIKE_MODE=gemini
```
```
go build -o /opt/landline-spike/landline-spike ./cmd/landline-spike
systemctl start landline-spike   # unit file: cmd/landline-spike/landline-spike.service
curl -s 127.0.0.1:8099/status
curl -s -X POST 127.0.0.1:8099/dial -d '{"phone":"+94XXXXXXXXX"}'
journalctl -u landline-spike -f   # look for "call ended" with media_stats.packets_in > 0
```

## Go / no-go
Go when, from the production host: registration stays up for 1 hour, an inbound and an outbound call each carry
audio both ways (`packets_in` and `packets_out` > 0, caller hears the tone/echo), and in `gemini` mode the agent
holds a conversation. If `packets_in` stays 0 on the real PBX, UDP from 124.43.80.117 is being filtered (§7.1).

## Local test against Asterisk
Asterisk 20 in Docker (`res_pjsip_transport_websocket`, `webrtc=yes`) was used for: registration, inbound and
outbound two-way audio (verified with Goertzel on MixMonitor recordings), 486 when full, ring-only + CANCEL/487,
and un-REGISTER on SIGTERM.
