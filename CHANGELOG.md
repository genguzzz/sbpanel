# Changelog

Each release lists what changed for people running sbpanel. The release notes on GitHub are built
from the release's section here (`tools/dist`); a tag without a section fails to release.

## Unreleased

### New
- Optional single sign-on: under Settings → Account & security the panel can be connected to an OpenID
  Connect provider (Pocket ID, Authelia, Keycloak, …). It is off until you turn it on. Only an identity
  that a signed-in admin has linked can sign in; password and passkey sign-in stay available.

## v0.4.12 - 2026-12-20

### Fixes
- Security: newer DTLS and DHCP libraries in the bundled sing-box. The old DTLS library let a
  peer bypass client authentication or impersonate the other side, and could be made to use
  too much memory or CPU during handshakes; the old DHCP library could crash on a malformed
  packet. Upgrade the panel and all nodes.

## v0.4.11 - 2026-12-20

### New
- Docker: the panel and nodes in containers upgrade (and roll back) from Settings → Updates with
  one click, with the same health check and automatic rollback as installed ones. Pull the image
  once (`docker pull ghcr.io/genguzzz/sbpanel`) and recreate the containers to get this; restarting
  a container still upgrades it too. A rollback made in the panel is kept across container
  restarts until you upgrade again there.

### Changes
- The panel no longer needs root: under systemd it runs as its own `sbmaster` user and still
  upgrades itself from Settings → Updates. New installs set this up; run the install command
  (`install.sh master`) again to switch an existing panel over, keeping its data. Upgrade the
  panel to this version first. `sbmaster reset-admin` and `import-3xui` can still be run as root.
  Nodes, and panels on OpenRC, keep running as root.
- Settings → Updates says why a panel can't upgrade itself, instead of a generic message.
- Builds use Go 1.26.12 and newer Go networking libraries, which fix security issues in HTTP,
  multipart form and international domain name handling.

### Fixes
- Upgrades from the panel or with `sbnode upgrade` / `sbmaster upgrade` now work on AlmaLinux,
  Rocky and RHEL hosts with SELinux enforcing. Before, SELinux stopped the upgrade before it
  began: the node stayed on the old version while the panel reported nothing wrong, and
  `sbnode upgrade` waited for minutes. An upgrade that can't start now fails right away, and both
  the panel and the command show why.

## v0.4.10 - 2026-12-19

### New
- The subscription page has a one-tap import for Clash Meta for Android. Android visitors no longer
  get "Clash Verge / mihomo" (a desktop client) offered as an Android app. If you had saved the
  theme's client list, the new client is shown too until you uncheck it; clients added in future
  versions behave the same way.

### Fixes
- Clash (mihomo) and sing-box clients now download routing rule lists through the proxy group
  instead of directly. GitHub is often unreachable from mainland China; a failed first download
  left the rule lists empty for a day, so mainland sites (WeChat, for one) went through the proxy
  instead of direct. With a GitHub mirror set for rule lists, downloads still go direct.

## v0.4.9 - 2026-12-16

### Fixes
- A new panel with no nodes yet no longer shows a blank page after login.

## v0.4.8 - 2026-12-07

### New
- Connection limits: cap how many proxied connections (to websites, TCP connections plus UDP
  sessions) a user may have open at once. Set "Connection limit" on a user for all their
  connections, or "Connections per user" on a traffic limit preset for its inbounds only. Each node
  enforces it on its own connections: a new connection over the cap is refused and open ones are
  left alone. UDP sessions count until they go idle (sing-box's UDP timeout). The user drawer
  shows open connections, and the Lines tab shows the busiest node against a preset's cap.
- Traffic limits can cap devices: set "Devices per user" on a preset and each attached user may be
  online from at most that many source IPs at once on its inbounds, counted across all nodes. A
  new device over the cap is refused there (or, with the "kick oldest" device policy, replaces the
  device connected longest); the user's other inbounds are unaffected. The size is now optional, so
  a preset can cap devices only. The user drawer's Lines tab shows devices online against the cap.

### Fixes
- After the panel is upgraded or restarted, nodes get the settings the new version sends (such as
  connection limits) right away, instead of only after the next change made in the panel.

### Changes
- Clicking a user in the overview's "Top users" list opens Traffic analysis filtered to that
  user, instead of the Users page.
- Device limits count an IPv6 /64 as one device, so a phone rotating through temporary IPv6
  addresses no longer uses up several slots. The users list counts online devices the same way.
  Update nodes along with the panel: older nodes ignore connection limits and preset device caps,
  and when the panel trims excess devices across nodes they drop those IPs on every inbound, not
  just the preset's. Don't downgrade the panel while a preset has no traffic size: older panels
  would treat it as used up.

## v0.4.7 - 2026-11-27

### New
- A "Report an issue" button in the header opens a new GitHub issue, prefilled with the panel
  version and browser so reports arrive with context.
- The sidebar (and the More sheet on phones) ends with "Powered by sbpanel <version>", linking to
  the source repository on GitHub, next to the same "Report an issue" link.

## v0.4.6 - 2026-11-19

### New
- Usage reset can follow a fixed day of the month (1–31; short months use their last day) or a
  node's monthly reset day, so a user's quota renews with the machine's billing cycle. The node's
  day is set under Nodes → Edit → Monthly reset day. The options read: Never, Daily, Mondays,
  Monthly on sign-up day, Monthly on a set day, Same as a node.
- Settings → Updates has a "View on GitHub" button for the latest release, next to its notes.

### Fixes
- Node upgrades no longer stay on "Restarting…" after the node is back: the new sbnode now reports
  the result once its upgrade helper has confirmed it, and the panel settles the status of nodes
  still on older versions.
- The header's update pill says when only nodes are behind ("2 nodes can upgrade to v0.4.5")
  instead of reading as if the panel were out of date.

### Changes
- Docker: one image, `ghcr.io/genguzzz/sbpanel:latest`. It downloads the newest release on every
  start, so releases no longer publish version-tagged images. Upgrade by restarting the container;
  `SBP_VERSION=vX.Y.Z` pins a release. The Add node Docker command and Settings → Updates say so.
- Traffic: "Clear all" in the filter bar is a × icon, and the bar fades at the edge that scrolls
  off on phones.

## v0.4.5 - 2026-11-18

### New
- Passkey sign-in: register passkeys under Settings → Account & security and sign in with one instead of a
  password and TOTP code. Failed attempts are rate-limited per client.
- Traffic: filter dimensions as a row of pills that open a picker, so picking a value no longer
  makes the page jump. On wide screens a toggle switches back to the side panel; phones get the
  row, scrollable sideways.
- Traffic: click an entry in the trend chart's legend to filter by it.

### Fixes
- Inbounds: a certificate imported by file path under Domains & certificates can be selected when
  creating an inbound.
- Inbounds: editing an inbound no longer complains that its own tag is taken; tags are unique per
  node.
- Inbounds: the DNS check lists every resolved address (IPv4 first) and says which node it points
  to, and names an address family the domain is missing.
- Phones: pages no longer shrink after some actions (the header was wider than the screen), and
  focusing an input no longer zooms in.

### Changes
- Clearer wording across the panel, e.g. "Technical details" → "View detailed logs".

## v0.4.4 - 2026-11-18

### Changes
- Dependency updates: Go modules, web packages, GitHub Actions, and the Docker base image
  (Alpine 3.22 → 3.24).
