# bookorbit-slskd-bridge

Search and download ebooks and audiobooks from Soulseek inside [BookOrbit](https://github.com/bookorbit/bookorbit), using your own [slskd](https://github.com/slskd/slskd).

BookOrbit can't talk to slskd directly. The bridge looks like two things BookOrbit already supports: a Torznab indexer for searching, and a qBittorrent client for downloading. No torrents are involved, and real torrents are refused.

It is made for a home network. It refuses internet addresses and anything that comes through a reverse proxy, and it sends no telemetry.

**You need** slskd 0.26.0 or newer, and BookOrbit (tested with v3.14.0). Please follow the law and slskd's and Soulseek's rules in what you download and share.

## Set up on Unraid

The examples use these folders. Change them if yours differ.

| On the server | In slskd | In the bridge and BookOrbit |
|---|---|---|
| `/mnt/user/downloads/soulseek-requests` | `/downloads/bookorbit-requests` | `/downloads/soulseek-requests` |

Don't use BookOrbit's Library Dock folder for this. Books would be imported twice.

### 1. slskd

On the Docker page, edit slskd and add:

- **Path:** container `/downloads/bookorbit-requests`, host `/mnt/user/downloads/soulseek-requests`, read/write.
- **Variable:** `SLSKD_API_KEY` with the value `role=readwrite;YOUR-KEY`. Make up a key of 16 characters or more, without `;` or `=`.

An empty `bookorbit-requests` folder appears in slskd's normal downloads folder. That is expected.

If you changed slskd's `transfers.download.destination.subdirectory`, make sure it isn't `{}`. That setting makes slskd ignore the bridge's folders.

### 2. The bridge

Run this once in the Unraid terminal to get the template:

```sh
wget -O /boot/config/plugins/dockerMan/templates-user/my-bookorbit-slskd-bridge.xml https://raw.githubusercontent.com/sireteanu/bookorbit-slskd-bridge/main/unraid/bookorbit-slskd-bridge.xml
```

Then go to **Docker > Add Container**, choose **bookorbit-slskd-bridge** under Template, and fill in:

- **slskd address:** for example `http://192.168.1.6:5030`
- **slskd API key:** only your key, without `role=readwrite;`
- **Torznab API key** and **Client password:** make up two new ones, 12 characters or more
- **Appdata:** check that it matches where you keep appdata

The log should say `slskd found`.

### 3. BookOrbit

On the Docker page, edit BookOrbit and add a **path**: container `/downloads/soulseek-requests`, host `/mnt/user/downloads/soulseek-requests`.

Then, in BookOrbit under **Settings > System > Requests**, add:

**Indexer**
- Type Torznab, address `http://192.168.1.6:9797`, and your Torznab API key
- Turn on **Allow private addresses**
- Categories: ebooks `7020`, audiobooks `3030`

**Download client**
- Type qBittorrent, address `http://192.168.1.6:9797`, user name `bookorbit`, and your client password
- Turn on **Allow private addresses**
- Path mapping: `/downloads/soulseek-requests` to `/downloads/soulseek-requests`

Turn off torrent indexers in BookOrbit, including those from Prowlarr. BookOrbit would send their results here, and after one refusal it can skip the Soulseek results as well. Usenet is not affected.

## Good to know

- **"Seeders"** in BookOrbit is a score for how quickly a download should start: free slots first, then short queues, then fast users.
- **Titles** only use words from the shared path. If the path doesn't name an author, neither does the title.
- **Long queues:** after 4 hours without progress, a second user is asked too, and the first to start wins. BookOrbit gives up after 12 hours, but the bridge keeps its place. Grab the same result again to pick it up.
- **Failures:** BookOrbit only shows `state "error"`. The reason is in the bridge's log and on its status page at `http://192.168.1.6:9797/` (same login as the download client).
- **Audiobooks:** the user's whole folder is read before downloading, so missing tracks are noticed. A missing disc folder is only noticed if the user's client lists it.
- **Clean-up:** downloads are deleted after 14 days, whether or not BookOrbit imported them. Only files the bridge downloaded are ever deleted.

## Settings

| Variable | Default | Meaning |
|---|---|---|
| `SLSKD_URL` | | slskd's address (required) |
| `SLSKD_API_KEY` | | slskd key with the readwrite role (required) |
| `TORZNAB_API_KEY` | | Login for searching (required) |
| `QBIT_USERNAME` | `bookorbit` | Login for downloading and the status page |
| `QBIT_PASSWORD` | | Password for the same (required) |
| `DOWNLOAD_DIR` | `/downloads/soulseek-requests` | The download folder in this container. BookOrbit is given this path |
| `SLSKD_SUBDIR` | `bookorbit-requests` | The same folder, inside slskd's downloads folder |
| `DATA_DIR` | `/config` | Where jobs are remembered |
| `QUEUE_STALL_MINUTES` | `240` | Ask a second user after this long without progress |
| `TRANSFER_STALL_MINUTES` | `15` | Restart a transfer that has gone silent |
| `RETRY_OTHER_USERS` | `true` | Try other users at all |
| `MAX_USERS_PER_BOOK` | `3` | Most users to try for one book |
| `KEEP_DAYS` | `14` | Delete downloads after this many days; `0` keeps them |
| `SEARCH_SECONDS` | `15` | Longest search. BookOrbit stops waiting after 20 |
| `SEARCH_EMPTY_SECONDS` | `7` | Stop this early if nothing was found |
| `LISTEN` | `:9797` | Address and port |
| `DEBUG` | `false` | More detail in the log |

The container runs as user 99, group 100.

## If something goes wrong

| Message | What to do |
|---|---|
| `slskd rejected the API key` | The key in slskd needs `role=readwrite;` in front. In the bridge it must not have it |
| `slskd finished, but ... files are not in ...` | The folder paths in step 1 and step 2 point to different places on the server |
| `can't write to ...` | Run `chown 99:100` on that folder on the server |
| BookOrbit: "The downloaded content is not readable" | Check BookOrbit's path and path mapping in step 3 |
| BookOrbit: "Soulseek did not answer in time" | Lower `SEARCH_SECONDS` |

## Credits

The idea of an slskd bridge comes from [slskd-lidarr-bridge](https://github.com/GeoffreyCoulaud/slskd-lidarr-bridge) (for music). No code was copied from it, BookOrbit or slskd. Licensed under [MIT](LICENSE).
