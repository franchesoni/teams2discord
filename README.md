# Teams to Discord bridge

This service forwards Microsoft Teams messages to a Discord channel.

Flow:

1. Microsoft Graph sends change notifications to this app.
2. The app fetches the full Teams message from Graph.
3. The app posts a formatted copy to Discord through a webhook.

Default mode is your personal Teams chats for one Entra user. Optional tenant-wide channel forwarding exists behind `ENABLE_CHANNEL_MESSAGES=true`, but that requires broader Graph permissions.

## Requirements

- Go 1.22+ or a recent Go toolchain
- A Discord webhook URL
- A Microsoft Entra app registration
- Microsoft Graph application permission `Chat.Read.All` or `Chat.ReadWrite.All`
- Admin consent for the Graph permission
- A public HTTPS URL that Microsoft Graph can call

## Configuration

Copy the template and fill it in:

```bash
cp .env.example .env
```

Required variables:

- `ADDR`
- `GRAPH_TENANT_ID`
- `GRAPH_CLIENT_ID`
- `GRAPH_CLIENT_SECRET`
- `GRAPH_USER_ID`
- `DISCORD_WEBHOOK_URL`
- `PUBLIC_BASE_URL`
- `SUBSCRIPTION_SECRET`

Current local deployment uses `ADDR=127.0.0.1:8008` behind Caddy.

## Run

Preferred local command:

```bash
just up
```

That recipe:

- rebuilds the binary,
- restarts the bridge,
- writes logs to `teams2discord.log`,
- verifies `http://127.0.0.1:8008/healthz`.

Manual run is also possible:

```bash
set -a
source .env
set +a
go run .
```

## Public routing

Microsoft Graph must be able to reach:

- `https://your-host/graph/notifications`
- `https://your-host/graph/lifecycle`

This machine is currently set up with Caddy to expose the bridge at:

- `https://node1.a68.io`

## Create subscriptions

Once the app is running and publicly reachable:

```bash
curl -X POST https://your-host/setup \
  -H "X-Setup-Token: your-subscription-secret"
```

That creates or renews the Graph subscriptions.

## Test

After `/setup` succeeds:

1. Receive a new Teams chat message.
2. Check the Discord channel tied to the webhook.
3. Expect a short delay while Graph notifies and the app fetches the message.

## Notes

- This is near-real-time, not literally zero-delay.
- The project does not create Discord channels for you.
- If Microsoft Graph permissions are missing or admin consent is not granted, forwarding will not work.
