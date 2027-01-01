# Browser sessions

An app with `browser.session` can browse from the agent's machine. The agent
runs a headless Chromium browser; DNS, `localhost`, LAN and internet traffic
all use this machine's network. The code is in `shellagent/browser`.

## Opening one

The app sends a `net` frame with `protocol: "browser"` and `action: "open"`
(no target). The reply is an ordinary bridge, so streams, relay fallback,
resumed sessions and update deferral work as for TCP. The hello feature
`browserSessions` tells apps whether the agent supports it.

## Records

Both directions carry `uint32 header length, uint32 body length` (big endian),
a JSON header and a binary body. The header's `t` names the message. The app
speaks first, with `view`; the agent sends nothing before that.

App to agent:

| `t` | Fields |
| --- | --- |
| `view` | `width`, `height` in CSS pixels, `scale` 1 to 2. Starts the picture |
| `ack` | `seq` of a shown frame. Frames stop while acks are missing |
| `pause`, `resume` | Stop and start the picture |
| `navigate`, `back`, `forward`, `reload` (`hard`), `stop` | Active tab; `url` must be http or https |
| `tab.new` (`url`), `tab.select`, `tab.close` (`id`) | Tabs |
| `mouse` | `kind` move, down, up or wheel; `x`, `y`, `button`, `buttons`, `clicks`, `mods`, `dx`, `dy` |
| `key` | `kind` down or up; `key`, `code`, `keyCode`, `location`, `text`, `mods`, `repeat`, `commands` |
| `text` | Inserts `text` (paste, IME) |
| `copy` | Answered by `copied`. Password fields answer empty |
| `pick` | `index` in the last `select` menu |
| `dialog` | `id`, `accept`, `value` |
| `auth` | `id` (tab), `user`, `password` |
| `certificate` | `id` (tab), `host`, `url`: accept until the browser exits |
| `file` (body), `files.done`, `files.cancel` | Files for the open chooser; `start` and `name` begin each one |
| `reset` | Ends the browser and deletes its profile |

`mods` is a bit set: Alt 1, Ctrl 2, Meta 4, Shift 8.

Agent to app: `ready` (`platform`, `browser`), `tabs`, `frame` (JPEG body),
`cursor`, `focus`, `select`, `dialog`, `dialog.closed`, `auth`, `certificate`,
`chooser`, `copied`, `download`, `notice`, `error`, and `closed` with a
`reason` of `replaced`, `reset` or `exited`. `select` has the list's `options`,
the `selected` index and its `place` in the view (`left`, `top`, `bottom`), which
is null inside a cross-origin frame.

## Limits that protect the machine

- The app never gets DevTools. On macOS and Linux the agent holds it over a
  private pipe. On Windows it is a random loopback port, which other programs
  of the same machine could reach.
- Only http and https addresses open. `file:` and `chrome:` are refused.
- The agent's own ports are blocked for every host name, because its settings
  page trusts loopback.
- The permission is `very-high` and is never part of a share.
- Root cannot run sessions: Chromium would need its sandbox turned off.
- Downloads go to the user's Downloads folder and never replace a file.

One connection drives an app's browser at a time; a newer one takes over. Tabs
stay for ten minutes after the last connection ends. Cookies and logins stay in
the app's profile until `reset`.

There is no audio, and DRM video does not play.

Set `DYNAPP_BROWSER_PATH` for the agent to choose the browser.
