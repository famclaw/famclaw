# Gateway Setup

FamClaw connects to Telegram and Discord so your family can chat with the AI from their existing messaging apps.

## Telegram

### 1. Create a bot

1. Open Telegram, search for `@BotFather`
2. Send `/newbot`
3. Choose a name (e.g., "FamClaw Family AI")
4. Choose a username (e.g., `famclaw_family_bot`)
5. Copy the **bot token**

### 2. Add to config

```yaml
gateways:
  telegram:
    enabled: true
    token: "123456789:ABCdefGHIjklMNOpqrSTUvwxYZ"
```

### 3. Link family accounts

Each family member messages the bot once. Then link their Telegram user ID to their FamClaw profile in the web dashboard.

To find a Telegram user ID: have them message the bot, then check the FamClaw logs:
```bash
sudo journalctl -u famclaw | grep "unknown account"
```

---

### Photos and image attachments

Photos sent on Telegram are forwarded to the AI as image attachments, even when the photo has no caption. Large images are downscaled (to fit 1280×720, aspect ratio preserved) before being sent, so oversized photos are still usable; images above 64 megapixels are not forwarded. When a file sandbox is configured, photos are also saved into the per-conversation sandbox and the conversation gets a "Saved attachment: `<name>`" confirmation, so image-editing and video tools can receive the photo via a local file path; vision forwarding is independent, so a save failure never drops the photo. To have the AI see and describe the image, set `llm.vision_profile` to a vision-capable model (see [ADVANCED_LLM.md](./ADVANCED_LLM.md)).

### Voice messages

Voice notes and audio clips sent on Telegram are transcribed into text before they reach the assistant, so a spoken request gets the same age/approval gating as a typed one. Telegram voice notes are OGG/Opus. This requires voice transcription to be enabled (see `tools.transcription` in the README); when it is not enabled, the assistant replies with a visible "voice isn't available" notice instead of silently dropping the message.

---

## Discord

### 1. Create a bot

1. Go to [Discord Developer Portal](https://discord.com/developers/applications)
2. Click **New Application** → name it "FamClaw"
3. Go to **Bot** → click **Add Bot**
4. Enable **Message Content Intent** under Privileged Gateway Intents
5. Copy the **bot token**

### 2. Invite the bot

Go to **OAuth2 → URL Generator**:
- Scopes: `bot`
- Bot Permissions: `Send Messages`, `Read Message History`

Copy the URL, open it, and add the bot to your family's Discord server.

### 3. Add to config

```yaml
gateways:
  discord:
    enabled: true
    token: "your-discord-bot-token"
```

### 4. Link accounts

Same as Telegram — each family member sends a message in the Discord server. The bot logs unknown accounts. Link them in the web dashboard.

**Photos and image attachments.** Images sent on Discord are forwarded to the AI as image attachments and downscaled the same way as Telegram (fit 1280×720, aspect ratio preserved), so oversized photos are still usable; images above 64 megapixels are not forwarded. When a file sandbox is configured, images are also saved into the per-conversation sandbox and the conversation gets a "Saved attachment: `<name>`" confirmation, so image-editing and video tools can receive the image via a local file path; vision forwarding is independent, so a save failure never drops the image. To have the AI see and describe the image, set `llm.vision_profile` to a vision-capable model (see [ADVANCED_LLM.md](./ADVANCED_LLM.md)).

**File attachments.** Discord message attachments are persisted to the agent sandbox (path-traversal-safe, extension/MIME-consistent, size-capped) so the agent can inspect images and files you upload. See `docs/SECURITY_MODEL.md` for sandbox confinement details.

**Voice messages.** Audio attachments — voice clips and audio files — sent on Discord are transcribed into text before they reach the assistant, so a spoken request gets the same age/approval gating as a typed one. This requires voice transcription to be enabled (see `tools.transcription` in the README); when it is not enabled, the assistant replies with a visible "voice isn't available" notice instead of silently dropping the message.

## WhatsApp

WhatsApp uses [whatsmeow](https://github.com/tulir/whatsmeow), a pure-Go
library that talks to WhatsApp over an outbound WebSocket — no business API
account, no public webhook, and no static IP required, so it works from a
home server behind NAT.

### 1. Enable the gateway

```yaml
gateways:
  whatsapp:
    enabled: true
    # store_path: "/var/lib/famclaw/whatsapp.db"  # optional; defaults to whatsapp.db next to the main database
```

### 2. Pair by QR code

On first start (or whenever the session store is missing), FamClaw prints a
rotating QR code to its log (stderr). On your phone: **Settings → Linked
devices → Link a device**, then scan the code. The paired-session credentials
are stored in the SQLite session file — back it up like any other secret, or
the family will have to re-scan. If nobody scans in time, the pairing times
out and FamClaw retries with a fresh code.

### 3. Link accounts

Same as Telegram — each family member messages the linked number. FamClaw
logs unknown accounts; link them in the web dashboard. Because a WhatsApp
personal account can open a DM to any number, reminders and proactive
notifications can reach a member on WhatsApp even before they message first
(unlike Telegram bots).

**Photos.** Images sent on WhatsApp join the same multimodal path as
Telegram/Discord: they are downscaled and routed to the configured image
profile for understanding, behind the policy gates.

**Voice messages.** Voice notes are transcribed into text before the policy
gates, exactly like on the other gateways (requires voice transcription to be
enabled).

**Outbound formatting.** Replies are plain text; WhatsApp's own `*bold*` /
`_italic_` markup is not translated from the model's markdown yet.

---

The same family member can be linked to multiple gateways. Emma's Telegram and Discord accounts all map to her FamClaw profile with her age-based policy.

---

## How identity works

Every gateway message goes through identity resolution:

```
Telegram msg from user 12345
  → identity.Resolve("telegram", "12345")
  → returns "emma" (or nil if unknown)
  → unknown accounts get onboarding message
  → known accounts get policy-checked AI response
```

The same family member can be linked to multiple gateways. Emma's Telegram and Discord accounts all map to her FamClaw profile with her age-based policy.

---

## Rapid-fire messages (debounce)

When someone sends several short messages back-to-back (e.g. a thought
followed seconds later by "And also..."), FamClaw waits a short window and
joins them into a single prompt, so you get one coherent reply instead of
two overlapping ones:

```yaml
gateways:
  message_debounce_ms: 2000  # default; 0 disables coalescing
```

Coalescing only joins plain-text messages from the same user in the same
chat. Messages with attachments or a leading `/` command are never joined,
and messages from different users or channels are always separate turns.

---

## Security notes

- Bot tokens are secrets — never commit them to git
- Use environment variables or the `config.yaml` (not checked into source control)
- The config file should be readable only by the famclaw user: `chmod 600 /opt/famclaw/config.yaml`
