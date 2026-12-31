# pmv-dl

Go CLI media downloader for VOD videos, galleries, playlists, direct HTTP/HTTPS (multi-range segmented with auto-resume), HLS (AES-128, fMP4, byte-range, separate audio), and MPEG-DASH (`.mpd`).

When `ffmpeg` is installed, downloaded `.ts` HLS outputs are remuxed to `.mp4` automatically unless `-remux-video ts` is passed.

Run `./pmv-dl -list-extractors` to see all supported sites (PMVHaven, PMVClub/GoonChan, PMVHero, FapTap, PMVTube, Gig.sex, NoodleMagazine/Mat6tube, Spreee, ProstoPorno, StarWanks, Ebalovo, Ruvideos, PornHao, Eporner, HeavyFetish, Yandex Video, and generic web/HLS).

## Usage

```bash
./pmv-dl [flags] <url> [url...]
```

### Flags

| Flag | Default | Description |
| :--- | :--- | :--- |
| `-o`, `-output` | `.` | Output directory, or `-` for stdout |
| `-q`, `-quiet` | `false` | Suppress non-error info and progress |
| `-quality` | `1080` | `1080`, `720`, `480`, `360`, `best`, `low` |
| `-threads` | `4` | Concurrent segment/image workers (`1-16`) |
| `-download-archive` | `""` | Record downloaded URLs and skip items already in file |
| `-force-overwrites` | `false` | Re-download and overwrite existing output files |
| `-r`, `-limit-rate` | `""` | Max rate in bytes/s (e.g. `500K`, `2M`) |
| `-cookies` | `""` | Netscape cookies file path or raw cookie string |
| `-cookies-from-browser` | `""` | Browser spec (e.g. `chrome`, `firefox`, `chrome:Default`) |
| `-add-header`, `-header` | `""` | `Name: Value` HTTP header (repeatable) |
| `-downloader`, `-external-downloader` | `native` | `native`, `ffmpeg`, `aria2c`, `curl`, `wget`, or `m3u8:native,http:aria2c` |
| `-downloader-args`, `-external-downloader-args` | `""` | Extra downloader args, e.g. `curl:--limit-rate 500k` (repeatable) |
| `-x`, `-extract-audio` | `false` | Extract audio only (requires `ffmpeg`) |
| `-audio-format` | `best` | `best`, `mp3`, `aac`, `m4a`, `opus`, `flac`, `wav` |
| `-audio-quality` | `5` | `0-9` VBR or bitrate like `192k` |
| `-remux-video` | `""` | Remux container: `mp4`, `mkv`, `mov`, `webm`, `ts` |
| `-recode-video` | `""` | Re-encode video: `mp4`, `mkv`, `webm`, `avi` |
| `-embed-metadata`, `-add-metadata` | `false` | Embed metadata tags |
| `-embed-thumbnail` | `false` | Embed cover art (`mp4`, `m4a`, `mkv`, `mp3`, `flac`) |
| `-k`, `-keep-video` | `false` | Keep intermediate file after post-processing |
| `-exec` | `""` | Run command on output (`{}` is replaced by file path) |
| `-postprocessor-args`, `-ppa` | `""` | Extra postprocessor args, e.g. `ExtractAudio:-b:a 192k` (repeatable) |
| `-ffmpeg-location` | `""` | `ffmpeg` binary path or containing directory |
| `-playlist-items` | `""` | Indices/ranges (e.g. `1,2,5-8`, `:5`, `3:`) |
| `-playlist-start` | `1` | 1-based start index |
| `-playlist-end` | `0` | 1-based end index (`0` = unlimited) |
| `-no-playlist` | `false` | Single item only when URL references a playlist |
| `-yes-playlist` | `false` | Full playlist/gallery (overrides `-no-playlist`) |
| `-no-images` | `false` | Skip images in galleries |
| `-images-only` | `false` | Images only in galleries |
| `-list-extractors` | `false` | Print supported extractors and exit |
| `-h`, `-help` | `false` | Show help and exit |
| `-v`, `-version` | `false` | Print version and exit |

### Examples

```bash
./pmv-dl "https://example.com/video/123"
./pmv-dl -r 500K "https://example.com/video/123"
./pmv-dl -downloader curl -downloader-args "curl:--limit-rate 500k" -quality 720 "https://example.com/video/123"
./pmv-dl -o - "https://example.com/video/123" | mpv -
./pmv-dl -x -audio-format mp3 -audio-quality 192k "https://example.com/video/123"
./pmv-dl -cookies-from-browser chrome -playlist-items 1,3-5 "https://example.com/playlist/123"
```

### Exit Codes

| Code | Meaning |
| :--- | :--- |
| `0` | Success |
| `1` | Download, post-processing, or I/O error |
| `2` | Invalid flags, rate limit, conflicting options, or missing URL |
| `3` | Extraction failed or no extractor matched |
| `4` | Missing external binary (`ffmpeg`, `curl`, `wget`, `aria2c`) |
| `5` | Batch or playlist finished with partial failures |
| `130` | Interrupted (`SIGINT` / `SIGTERM`) |

## Build & Releases

Requires Go 1.26+.

```bash
./build.sh        # local build (version from git tag/commit)
./build.sh --all  # all release binaries + SHA256SUMS.txt in ./dist/
```

Versions come from git tags rather than source constants. Pushes to `main` update the rolling `nightly` pre-release; pushing a `v*` tag or dispatching with `bump` (`patch`, `minor`, `major`) publishes a versioned release.

## License

[MIT](LICENSE)
