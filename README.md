# Earshot

**License: MIT** (see [LICENSE](LICENSE))

Call your own Twilio number and put the phone on the table. Earshot stays silent and listens. When you need something mid-conversation, tap a key and it texts you the answer in a few seconds, drawing on what was just said, your memory of past calls, and your Gmail, Calendar, Drive/Docs, Jira and Confluence.

| Key | What you get by text |
|---|---|
| 1 | Whatever you most likely need right now, inferred from the last minute |
| 2 | Exactly what was just said (numbers, names, dates) |
| 3 | The doc, email or ticket that was just mentioned, with a link |
| 4 | A brief on who you're with and your history |
| 5 | Save the last thing said to memory ("✓ saved") |
| 0 | Bookmark this moment for the post-call summary |

After you hang up you get a summary text. Memory updates live during the call (mem0-style add/update/delete), and each call is linked to the calendar event it most likely belongs to.

Design: [ARCHITECTURE.md](ARCHITECTURE.md). Built on Twilio Media Streams (bidirectional `<Connect><Stream>`, for DTMF), Deepgram nova-3 streaming, and Claude.

## Run locally

Requires Go 1.26 (`GOTOOLCHAIN=auto` fetches it).

```bash
cp .env.example .env    # fill in keys; DEV_MODE=1 for local testing
go run .
```

Try a whole call with no phone and no Deepgram (needs `DEV_MODE=1` and a Claude key):

```bash
go run ./cmd/sim -script cmd/sim/demo.txt
```

Or drive it interactively: `go run ./cmd/sim`, then type `1: some words`, `tap 1`, `hangup`.

## Connect a real phone number

1. `ngrok http 8080` and set `PUBLIC_URL` to the https URL.
2. In the Twilio console, set your number's Voice webhook to `POST {PUBLIC_URL}/voice`.
3. Set `OWNER_PHONE` to your mobile number and `DEV_MODE=0`.
4. For texts, use `NOTIFY_CHANNEL=sms` with a registered (A2P 10DLC or toll-free) number, or `whatsapp` with the Twilio WhatsApp sandbox.
5. Connect Google at `{PUBLIC_URL}/connect/google`; Atlassian uses the API token in `.env`.

On iPhone, set the call's mic mode to Standard or Wide Spectrum. Voice Isolation filters out the other people in the room.

Recording people requires consent in many places (all-party-consent US states include CA, FL, IL, MA, PA and WA). Tell people in the room.
