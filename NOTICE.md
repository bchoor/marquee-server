# Notices

Copyright (C) 2026 bchoor

marquee-server's own code is licensed under the PolyForm Noncommercial License 1.0.0 (see LICENSE). Commits before this licence change were published under the Apache License 2.0 and remain available under it.

The container image also ships third-party software under its own licences:

- **jellyfin-ffmpeg** (https://github.com/jellyfin/jellyfin-ffmpeg), GPL-3.0, including the bundled Intel media VAAPI driver. It runs as a separate process; marquee-server does not link against it.
- **Debian bookworm** base packages, under their respective licences.
- The admin UI (`ui/`) bundles React, TanStack Query, TanStack Router and @columenlabs/lumen-ui, all MIT.
