<p align="center">
<img width="400" height="240" alt="mediastorm logo with yellow lightning bolt" src="backend/handlers/static/app-logo-wide.png" />
</p>

# mediastorm

mediastorm is a self-hosted streaming platform for movies, TV and live TV. It brings Usenet, debrid services, personal media libraries and IPTV together behind native iOS, tvOS, Android and Android TV apps and a web app.

[iOS & tvOS TestFlight](https://testflight.apple.com/join/6uMySrhk) · [Android APK](https://github.com/godver3/mediastorm/releases/download/android-native-latest/mediastorm-android.apk) · [Android TV APK](https://github.com/godver3/mediastorm/releases/download/androidtv-native-latest/mediastorm-androidtv.apk) · [Releases](https://github.com/godver3/mediastorm/releases) · [Discord](https://discord.gg/kT74mwf4bu)

## Features

- **On-demand streaming** from Usenet and torrent sources, ranked with Sonarr/Radarr-style [quality presets](backend/QUALITY_PRESETS.md) and streamed through built-in Usenet or a debrid provider.
- **Personal libraries:** local media, Plex and Jellyfin alongside discovered content.
- **Live TV and DVR** with EPG and scheduled recordings.
- **Profiles:** per-profile watchlists, progress, history, lists and recommendations, with PINs and kids restrictions.
- **Playback** in the native apps (with offline downloads on mobile), the browser, Google Cast/DLNA, stock Jellyfin apps via the [Jellyfin Bridge](guides/jellyfin-bridge.md) and Plex apps via the [Plex Bridge](guides/plex-bridge.md).
- **Remote access** through encrypted Iroh connection invites, with no inbound ports.

## Supported Integrations

| Area | Supported services and protocols |
| --- | --- |
| Debrid | Real-Debrid, TorBox, AllDebrid, Premiumize, Debrid-Link, Torrin |
| Usenet streaming | Built-in NNTP, SABnzbd-compatible engines, AltMount, NZBDav/NZBDavEx, Decypharr, InfiniDysk-compatible setups |
| Usenet indexers | Newznab, Prowlarr |
| Torrent and direct-stream sources | Torrentio, Prowlarr, Jackett, Zilean, AIOStreams, Nyaa, Comet, MediaFusion, Internet Archive |
| Media libraries | Local media, Plex, Jellyfin |
| Live TV | M3U, HDHomeRun (with automatic guide), Xtream Codes, Stalker Portal, Stremio add-ons, XMLTV EPG |
| Lists and scrobbling | Trakt, Simkl, MDBList, Letterboxd |
| Subtitles | Embedded tracks, OpenSubtitles, SubDL |
| Metadata | TMDB (required), optional TVDB and MDBList |
| AI recommendations | Gemini, OpenAI, Anthropic, OpenRouter, NanoGPT, LinkAPI, Ollama ([setup](guides/ai-recommendations.md)) |

A typical install needs a free [TMDB API key](https://www.themoviedb.org/settings/api) plus at least one content source: Usenet, debrid, a media library or Live TV.

## Quick Start

1. Download [`docker-compose.yml`](docker-compose.yml) and create a `.env` file beside it:

   ```dotenv
   POSTGRES_PASSWORD=replace-with-a-long-random-password
   TZ=Etc/UTC
   # Optional: run as the owner of the cache directory (default is root)
   PUID=1000
   PGID=1000
   ```

2. In `docker-compose.yml`, replace `/host/cache/location` with your cache directory. If you set `PUID`/`PGID`, that user must already be able to write to it (`sudo chown -R "$(id -u):$(id -g)" /path/to/cache`).

3. Run `docker compose up -d`.

4. Open `http://localhost:7777/admin`, sign in as `admin` / `admin`, and choose a new password.

5. Add your TMDB key under **Settings → Metadata**, configure a content source, and run the connection tests. Then sign in from an app or open `http://localhost:7777/watch`.

> [!WARNING]
> Do not expose mediastorm directly to the public internet. Use a VPN such as [Tailscale](https://tailscale.com/), or mediastorm's Iroh connection invites.

> [!NOTE]
> mediastorm is developed with assistance from large language models. It is provided without warranty; use it at your own risk.

**Backups:** settings, metadata cache and recordings live in the cache directory, and accounts and watch data live in PostgreSQL. Back up both, or use **Admin → Backups**.

## Clients

- **Native apps:** iOS and tvOS via [TestFlight](https://testflight.apple.com/join/6uMySrhk) (one invite covers both). Android [phone/tablet APK](https://github.com/godver3/mediastorm/releases/download/android-native-latest/mediastorm-android.apk) (Downloader code [`8853271`](https://aftv.news/8853271)) and [Android TV APK](https://github.com/godver3/mediastorm/releases/download/androidtv-native-latest/mediastorm-androidtv.apk) (Downloader code [`6740631`](https://aftv.news/6740631)). Android apps update themselves.
- **Browser:** `/watch` (web app), `/account` (account management), `/admin` (server setup).
- **Jellyfin apps:** enable **Admin → Integrations → Jellyfin Bridge** and add `http://<host>:8096` as a server. See the [Jellyfin Bridge guide](guides/jellyfin-bridge.md).
- **Plex apps:** enable **Admin → Integrations → Plex Bridge** (port `32400`) and link a Plex account, one for everybody or each user their own. The server then shows up in Plex apps signed in to that account. Profiles that may record live TV can plan recordings from apps that offer it; the official Plex apps do so only with a Plex Pass. See the [Plex Bridge guide](guides/plex-bridge.md).
- **Remote access:** create a connection invite in the admin panel and enter its short code on the app's login screen. Traffic is end-to-end encrypted and may go through a relay; expect lower throughput than on the LAN.

| Device | mediastorm | Jellyfin Bridge | Plex Bridge |
| --- | --- | --- | --- |
| iPhone, iPad, Apple TV | App (TestFlight) | Swiftfin, Infuse | Plex |
| Android phone, tablet | App (APK) | **Jellyfin**¹, **Plezy** | **Plex** |
| Android TV, Fire TV (Fire OS) | App (APK) | **Jellyfin**, **Plezy** | Plex |
| Fire TV (Vega OS) | – | Moonfin | Plex (limited) |
| Samsung TV | – | **Jellyfin** (2021 and newer) | Plex |
| LG TV, Xbox | – | Jellyfin¹ | Plex |
| Roku | – | Jellyfin | Plex |
| PlayStation, Vizio, Hisense VIDAA | – | – | Plex |
| Windows, macOS, Linux | Browser (`/watch`) | **Jellyfin Desktop**¹, **Plezy** | **Plex Web** |
| Chromecast, DLNA TVs | Cast from the mobile app | – | – |

**Bold** apps have been tested with the bridge; the others should work but are untested.\
¹ Needs the Jellyfin web client: turn on **Download and Update Automatically** in the Jellyfin Bridge settings.

More guides: [Account-scoped Live TV](guides/live-tv-accounts.md), [Regional discovery rows](guides/regional-discovery.md), [NZB download budget](backend/internal/nzbfetch/README.md).

## Troubleshooting

- **Backend not healthy:** `docker compose ps`, then `docker compose logs mediastorm` and `docker compose logs postgres`.
- **Permission errors:** make sure the `PUID`/`PGID` user can write to the cache directory.
- **Database errors:** `POSTGRES_PASSWORD` must not change after PostgreSQL's first start; the volume keeps the original password.
- **No playable results:** check the TMDB key and content source, then run the admin connection tests.
- **Forgotten password:** `docker compose exec mediastorm ./mediastorm recover-account -master -generate` (or `-username <name>` for a sub-account).

## Development

See [CONTRIBUTING.md](CONTRIBUTING.md). The native clients live in [mediastorm-native-apple](https://github.com/godver3/mediastorm-native-apple) and [mediastorm-native-android](https://github.com/godver3/mediastorm-native-android).

## Acknowledgments

Thanks to [nzbdav](https://github.com/nzbdav-dev/nzbdav) and [altmount](https://github.com/javi11/altmount) for paving the way with Usenet streaming. Inspired by [plex_debrid](https://github.com/itsToggle/plex_debrid) and [Riven](https://github.com/rivenmedia/riven). Title parsing by [Parsett (PTT)](https://github.com/dreulavelle/PTT). Powered by [FFmpeg](https://ffmpeg.org/), [yt-dlp](https://github.com/yt-dlp/yt-dlp), [AetherEngine](https://github.com/superuser404notfound/AetherEngine) (iOS/tvOS) and [Media3 ExoPlayer](https://github.com/androidx/media) (Android).

## Star History

<a href="https://star-history.com/#godver3/mediastorm&Date">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=godver3/mediastorm&type=Date&theme=dark" />
    <source media="(prefers-color-scheme: light)" srcset="https://api.star-history.com/svg?repos=godver3/mediastorm&type=Date" />
    <img alt="Star History Chart" src="https://api.star-history.com/svg?repos=godver3/mediastorm&type=Date" />
  </picture>
</a>

## License

MIT
