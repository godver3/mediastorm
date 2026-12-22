# Plex Bridge
mediastorm can also act as a Plex Media Server, so the official Plex apps can browse and play. Turn it on under **Admin → Integrations → Plex Bridge**, where its settings are too. It runs only while enabled, and every setting applies without a mediastorm restart.

Plex apps find a server through a Plex account. There are two ways to link one, and both can be used at the same time:

| | One account for everybody | People's own accounts |
|---|---|---|
| Who links | the admin, on the admin page | each user, for a profile of their own |
| Who gets in | the owner, their Plex Home and everyone the server is shared with at plex.tv, each with the profile the admin gives them | only the person who linked, always with that profile |
| Servers in Plex | one | one per linked profile |
| Port | `32400` | the same |

The same profile, and even the same Plex account, may be used in both ways; the account then sees two servers.

## One account for everybody
**Link with Plex** opens plex.tv, where the owner approves the link. Then choose a profile for each person on the list; someone without a profile is refused, as is a profile whose account has expired or was deleted; the page says so. Sharing and Plex Home are managed at plex.tv, as for a Plex server.

## People's own accounts
1. On the admin page, turn on **People's Own Accounts** (off by default) and save. The admin needs no Plex account for this.
2. Users open **Settings → Profile** in the web app (`/watch`) with the profile to link, press **Link Plex account** and approve the link at plex.tv. mediastorm never sees the Plex password.
3. In the Plex apps, signed in with that account, the server appears as `<Server Name> (<profile name>)`.

- **Only for that profile:** each link is a Plex server of its own with its own identity and certificate. People it is shared with at plex.tv, and other members of the same Plex Home, are refused. **Access Without Sign-in** does not apply to it.
- **All on one port:** apps connect by a name plex.tv makes for each server (`…plex.direct`), which tells the servers apart. By a bare address without TLS the account's token does; if the same account is linked to several servers, it leads to the first of them.
- **Own accounts need these names.** Until plex.tv has signed a new server's certificate (usually less than a minute after linking; at most five a day for a server that is linked again and again), and in networks where they do not resolve, some apps do not find an own server: without a name they are shown the main one. If the router blocks the names (DNS rebind protection), allow `plex.direct` there. The same goes for a reverse proxy with a domain of its own.
- **The admin page lists** every linked profile with its Plex account, state and last error, and can remove a link.
- **Turning it off** (or the whole bridge) stops these servers but keeps the links and identities, so turning it on again brings everything back. While it is off, users can still remove their link.
- **Links end by themselves** when the profile or its account is deleted or the profile moves to another account; plex.tv is told to forget the server. If it cannot be reached, mediastorm keeps trying for a week. Access ends at once in any case. An expired account is refused at once too; mediastorm deletes it within an hour, and its links end with it.
- **Failures stay separate:** an error at plex.tv concerns only the server it is about. Only the port is common: if it is taken, no server runs until it is free, which is tried every half a minute.

## Port and addresses
- **Docker:** publish the port. Own accounts need no others:
  ```yaml
  ports:
    - "7777:7777"
    - "32400:32400"
  ```
- **Published Addresses:** in a Docker bridge network mediastorm sees only the container's address, so enter the host's, such as `http://192.168.1.5:32400`. They go for all servers. Without an entry the addresses of the machine itself are used.
- **From outside the home:** forward the port in the router and add the outside address to the published addresses.

## Access without sign-in
Some apps can add a server by its address. For them, name the networks and one profile under **Access Without Sign-in**; every device in there can then use everything the profile may, recordings included. Requests that a reverse proxy marks as forwarded, and those from websites other than app.plex.tv, need a Plex account all the same. A proxy that adds nothing cannot be told from a device, so never enter the address of a proxy or of Docker's gateway: everyone behind it would get in. If the app uses a name of your own domain instead of an address, add it under **Published Addresses**, or it is refused too.

Nobody can enter a profile's PIN here. While PINs are enforced, a profile that has one is refused.

## Good to know
- Plex apps do not ask for mediastorm's PINs. Who signs in with a Plex account that has a profile uses that profile; the sign-in takes the PIN's place.
- Changing a mediastorm password does not end the links of own accounts. Unlink on the Profile page for that; it also ends what is playing.
- Plex Web plays a recording that is still running up to where it was when playback began. Start it again to go on.
- The Plex bridge uses the parts of the [Jellyfin Bridge](jellyfin-bridge.md) for libraries, playback and progress, also while that one is turned off. How streams are prepared follows its playback settings; changing its settings interrupts what is playing in Plex apps.
- Profiles that may record live TV can plan, change and cancel recordings from Plex apps that offer it; mediastorm does the recording. The official apps offer it only if the linked account has a Plex Pass.
- plex.tv learns the server name (with the profile's name for own accounts), its addresses and the server version, as from any Plex server. For own accounts the profile name goes to that person's Plex account only.
- Secure connections use a certificate from plex.tv per server. plex.tv limits how often one may be requested, so a new link can take a while until it has one; unlinking and linking the same profile again does not get around this.
- The files are in the cache directory under `plex_bridge/`: the shared link directly in it, own accounts in `own_accounts.json` and `own/`. They hold access tokens, so treat a backup like a password.
