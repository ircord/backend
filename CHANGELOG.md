# Backend changelog

## Unreleased

## v0.17.0 — 2026-12-14

### New

- Signed-in accounts can join server-wide voice channels.
- Server owners can create, edit, and delete voice rooms without restarting the server.

### Improved

- Configure voice channels with audio bitrates up to 192 kbps.

## v0.16.1 — 2026-12-12

## v0.16.0 — 2026-12-07

### New

- Once your app supports it, channel operators can tag their channel as news or gallery and choose whether it takes part in server-wide views. Secret, private, invite-only and keyed channels stay out unless their operators include them. Links and search can show only those channels, filter them by tag, and leave out NSFW channels.
- Once your app supports it, server owners can add their own channel tags beside news and gallery, rename them, and remove them. Channel operators choose these tags like the built-in ones, and they work as filters. A removed tag disappears from every channel and every saved filter.
- Server operators can list, add, rename and remove these channel tags with the operator token, so the command-line tool can manage them once it supports it.

## v0.15.0 — 2026-12-02

### New

- Once your app supports it, you can link a bot account to your own account and manage its profile, picture and password from Settings, without signing in as the bot. You can hand a bot over to another account. A bot's profile card shows who manages it, with a link to that person's profile, and server owners can assign, change and remove a bot's owner in Administration.

## v0.14.0 — 2026-11-30

### New

- Once your desktop app supports it, you can change your password or delete your account from the desktop app with a passkey. You confirm with the passkey in a browser page signed in to the same account. The page tells you which of the two the app asked for, and the confirmation works only for that one.

## v0.13.0 — 2026-11-30

### New

- Once your desktop app supports it, you can turn on a passkey for adding devices to your encrypted chats from the desktop app, through a browser page signed in to the same account where you confirm with that passkey.

## v0.12.0 — 2026-11-29

### New

- You can let a passkey add a new device to your encrypted chats, instead of entering a code on another device. It stays off until you turn it on for a passkey in an app that supports it. The server can't open what it keeps for this. Removing the passkey, an operator's password reset or starting fresh turns it off again.

## v0.11.0 — 2026-11-29

### New

- The server supports passkeys. Once your app offers them, you can add passkeys to your account and sign in with one instead of your password. A passkey can also confirm a password change or account deletion if you forget the password. An operator's password reset now also removes the account's passkeys.

## v0.10.0 — 2026-11-28

### New

- Experimental encrypted chats, still behind the owner's encryption setting, now reach people on other IRCord servers of the home network, and people can start encrypted groups. A group lives in its own invite-only channel; the person who created it and the admins they appoint decide who is in it. Every message in an encrypted group notifies unless the group is muted.
- If encryption for an account is already set up on another IRCord server, this server says so instead of setting up a second set of keys.

### Fixed

- Your other devices on this IRCord server now receive the invitation to encrypted chats and groups that you start or add them to. Before, only other accounts received it, so your other devices could not read those chats.

## v0.9.0 — 2026-11-28

### New

- Server operators can turn on experimental end-to-end encrypted direct messages between people on the server's home network. The server delivers these messages but can't read them, and keeps them out of search, link lists, the inbox text and notification text.
- Server owners can turn encrypted direct messages on or off in Administration, without a restart. Turning them off deletes nothing: devices with keys can still read earlier encrypted messages, but nobody can start new ones. Setting IRCORD_E2EE (off or experimental) locks the choice so owners can't change it.

## v0.8.2 — 2026-11-27

### New

- Servers keep an instance-wide high score table for the GPUI client's Ircoid game, seeded once on first start.

## v0.8.1 — 2026-11-25

### Fixed

- Removing an IRC network no longer stalls other accounts that are using IRCord.
- IRCord starts while pending account changes wait for the associated IRC server.
- IRCord stops retrying an unfinished signup or password change after three automatic attempts.

## v0.8.0 — 2026-11-24

### New

- Servers can keep the files people post on the IRC network's own file host.

## v0.7.8 — 2026-11-24

### Fixed

- Profile pictures from people on other IRCord servers now show instead of their initial.

## v0.7.7 — 2026-11-23

### Fixed

- Links written as `[text](url)` show in the link gallery and preview under their real address.

## v0.7.6 — 2026-11-21

### Fixed

- Server owners keep access to message deletion and bot marking when the app reconnects.

## v0.7.5 — 2026-11-21

### New

- Applications can read and save account settings, saved GIFs, emoji usage, and themes through the documented account API.

## v0.7.4 — 2026-11-21

- The backend checks and container publish run from the backend repository.

## v0.7.3 — 2026-11-21

### New

- Signed-in clients can read the backend version and release notes.
