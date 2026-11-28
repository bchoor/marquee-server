# Notices

marquee-server's own code is licensed under the Apache License 2.0 (see LICENSE).

The container image also ships third-party software under its own licences:

- **jellyfin-ffmpeg** (https://github.com/jellyfin/jellyfin-ffmpeg), GPL-3.0, including the bundled Intel media VAAPI driver. It runs as a separate process; marquee-server does not link against it.
- **Debian bookworm** base packages, under their respective licences.
