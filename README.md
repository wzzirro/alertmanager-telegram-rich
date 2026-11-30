# alertmanager-telegram-rich

An Alertmanager webhook receiver that posts alerts to a Telegram group as
[rich messages](https://core.telegram.org/bots/features#rich-messages) and
**keeps them up to date** instead of adding a new message for every change.

Alertmanager's built-in Telegram integration can only send new messages, so a
busy chat turns into a stream of 🔴 and 🟢 where it is hard to tell what is
still firing. This bridge keeps one message per alert group:

- **One card per alert group.** It is edited in place as alerts of the group
  fire and resolve: a table shows every alert, firing ones first, resolved ones
  struck through with how long they lasted. When everything is resolved the card
  turns 🟢 and the bot replies to it with a short "resolved" message, because
  edits make no sound.
- **Buttons.** 🔕 *1 h*, *until morning* and *1 day* create a silence in
  Alertmanager for the group (and 🔔 lifts it); 👀 *On it* marks who took the
  alert. The bot answers with an
  [ephemeral message](https://core.telegram.org/bots/features#ephemeral-messages)
  that only the person who pressed sees.
- **A pinned summary** of what is firing now, read from the Alertmanager API
  and edited only when it changes. Every alert name is a collapsed block that
  opens to the list of everything firing under it, with links to its cards.
- **Reconciliation.** Every minute the cards are compared with Alertmanager,
  so alerts resolved while silenced, or while the bridge was down, are not left
  red forever.
- **Reminders.** A repeat notification of an unchanged group (Alertmanager's
  `repeat_interval`) moves its card to the bottom of the chat after
  `REPOST_AFTER`, so long-running alerts are not forgotten.
- Times are shown in each reader's own time zone (`<tg-time>`); punycode host
  names (`xn--…`) in labels and annotations are shown in Unicode; English and
  Russian texts.

Requires a Telegram Bot API with rich messages (10.3+) and ephemeral replies
to callback queries (10.4).

## How it works

```
Alertmanager --webhook--> bridge --Bot API--> Telegram group
      ^                     |  ^
      +---- API v2 ---------+  +-- getUpdates (button presses)
  (silences, reconciliation, summary)
```

Notifications, button presses and reconciliation are handled one at a time.
The webhook answers only after Telegram accepted the message, so when Telegram
is unreachable Alertmanager retries and `AlertmanagerFailedToSendAlerts` fires.

The state (which message shows which group) is kept in a file or in a
Kubernetes ConfigMap. Without it the bridge works, but forgets its cards on
restart.

The bot receives button presses with long polling (`getUpdates`), so it needs
no public address, but **no other program may poll updates with the same bot
token**. Sending with the same token, e.g. from Alertmanager's own Telegram
integration, is fine.

## Configuration

| Variable | Default | |
|---|---|---|
| `TELEGRAM_BOT_TOKEN` / `TELEGRAM_BOT_TOKEN_FILE` | — | Bot token, or a file with it. Required. |
| `TELEGRAM_CHAT_ID` | — | The group, e.g. `-1001234567890`. Required. |
| `TELEGRAM_THREAD_ID` | | Default forum topic. Leave unset for General. |
| `TELEGRAM_RECEIVER_THREADS` | | Comma-separated `receiver=topic_id` pairs, e.g. `telegram-db=42,telegram-ci=43`. Other receivers use the default topic. |
| `TELEGRAM_API_URL` | `https://api.telegram.org` | |
| `ALERTMANAGER_URL` | | e.g. `http://alertmanager:9093`. Needed for silences, the summary and reconciliation. |
| `ALERTMANAGER_RECEIVER` | | Receiver name the bridge serves; the summary shows only its alerts. |
| `ALERTMANAGER_PUBLIC_URL` | | Alertmanager UI address for a link button on cards. |
| `STATE_CONFIGMAP` | | Keep the state in this ConfigMap of the pod's namespace (created on first save). |
| `STATE_FILE` | | Or keep it in this file. |
| `LANGUAGE` | `en` | `en` or `ru`. |
| `TIMEZONE` | `UTC` | For "until morning" and fallback times. |
| `MORNING_HOUR` | `9` | When "until morning" ends. |
| `SILENCE_BUTTONS` | `true` | |
| `SUMMARY` / `SUMMARY_PIN` | `true` | Post and pin the summary. Pinning needs the *Pin messages* admin right. |
| `RESOLVED_REPLY` | `true` | Reply to a card when it is resolved. |
| `REPOST_AFTER` | `6h` | Move a still firing card down on a repeat notification; `0` disables. |
| `RECONCILE_INTERVAL` | `1m` | `0` disables reconciliation and the summary. |
| `ALLOWED_USERS` | | Comma-separated Telegram user ids allowed to press buttons; empty allows every member. |
| `MAX_ROWS` | `30` | Alerts listed in a card and in the summary. |
| `WEBHOOK_TOKEN` | | Require `Authorization: Bearer <token>` on the webhook. |
| `LISTEN_ADDRESS` | `:8080` | Serves `POST /alert`, `/metrics`, `/healthz`. |
| `HTTPS_PROXY`, `NO_PROXY` | | Used for the Bot API only. |

Alerts are named by their `alertname` and located by the labels that differ
between the alerts of a group (or, for one alert, by `instance`, `pod`, `node`,
`host`, …). The `summary` and `description` annotations are shown; `runbook_url`
and `dashboard_url` become link buttons.

## Alertmanager

```yaml
receivers:
  - name: telegram
    webhook_configs:
      - url: http://alertmanager-telegram-rich:8080/alert
        send_resolved: true
route:
  receiver: telegram
  group_by: [alertname, instance]
```

`send_resolved: true` is required. Receivers in `TELEGRAM_RECEIVER_THREADS`
can all use the same webhook URL and bot. An open card keeps its original
topic for reposts and resolved replies. The existing summary stays in the
default topic and uses `ALERTMANAGER_RECEIVER` to filter alerts.

Silences created by the buttons match the
group labels of the card, so `group_by` decides what one button silences.

## Kubernetes

[`deploy/kubernetes.yaml`](deploy/kubernetes.yaml) runs the bridge with its
state in a ConfigMap. Run exactly one replica.

Image: `ghcr.io/wzzirro/alertmanager-telegram-rich:<version>`.

## Telegram group

Add the bot to the group. To pin the summary, make it an admin with the
*Pin messages* right; everything else works without admin rights.

## Metrics

`alertmanager_telegram_notifications_total{status,result}`,
`alertmanager_telegram_telegram_requests_total{method,result}`,
`alertmanager_telegram_alertmanager_requests_total{op,result}`,
`alertmanager_telegram_callbacks_total{action,result}`,
`alertmanager_telegram_open_cards`,
`alertmanager_telegram_last_reconcile_timestamp_seconds`,
`alertmanager_telegram_state_save_errors_total`.

## License

GPL-3.0
