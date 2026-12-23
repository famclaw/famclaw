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

Photos sent on Telegram are forwarded to the AI as image attachments, even when the photo has no caption. To have the AI see and describe the image, set `llm.vision_profile` to a vision-capable model (see [ADVANCED_LLM.md](./ADVANCED_LLM.md)).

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

**File attachments.** Discord message attachments are persisted to the agent sandbox (path-traversal-safe, extension/MIME-consistent, size-capped) so the agent can inspect images and files you upload. See `docs/SECURITY_MODEL.md` for sandbox confinement details.

**Voice messages.** Audio attachments — voice clips and audio files — sent on Discord are transcribed into text before they reach the assistant, so a spoken request gets the same age/approval gating as a typed one. This requires voice transcription to be enabled (see `tools.transcription` in the README); when it is not enabled, the assistant replies with a visible "voice isn't available" notice instead of silently dropping the message.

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
