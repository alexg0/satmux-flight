# Third-party code

## voska/satmux (MIT)

The relay and the local client are [voska/satmux](https://github.com/voska/satmux), copied at commit
`6c5ff0dc1620d568b8ae3352e61885c59b94610f` (Dec 14, 2026). These packages are copied unchanged, except that
the module path in their import lines is `github.com/alexg0/satmux-flight` instead of `github.com/voska/satmux`:

| Here | Upstream |
| --- | --- |
| `internal/client` | `internal/client` |
| `internal/relay` | `internal/relay` |
| `internal/wire` | `internal/wire` |
| `internal/sysproxy` | `internal/sysproxy` |

Their tests came along (`internal/client/e2e_test.go`, `internal/wire/wire_test.go`). Everything else in this
repository (commands, backends, config, doctor, routing, packaging) is new code.

To check the copy: clone voska/satmux at the commit above, replace the module path in each file with sed, and
diff against the four folders. Nothing else differs.

```
MIT License

Copyright (c) 2026 voska

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

## Th0rgal/satmux (MIT)

The idea, and the first working relay for airplane Wi-Fi, come from
[Th0rgal/satmux](https://github.com/Th0rgal/satmux). satmux-flight does not include its code; voska/satmux is a
Go rewrite of it, and this project runs that rewrite.

## Go modules

[kong](https://github.com/alecthomas/kong) (MIT), [brotli](https://github.com/andybalholm/brotli) (MIT),
[go-toml](https://github.com/pelletier/go-toml) (MIT), and `golang.org/x/term` (BSD-3-Clause). Their
licenses are in the module cache and in each module's repository.

## SagerNet/sing-box (GPL-3.0 with added terms), not included

Router mode downloads SagerNet's own OpenWrt package of [sing-box](https://github.com/SagerNet/sing-box) 1.14.10 onto
the router at `router install`, checks its SHA-256, and copies the `sing-box` program and the licence file onto the
router. sing-box is never part of this repository or of a satmux-flight release, and satmux-flight links none of its
code; it runs as a separate program. The phone server (`phone enable`) likewise runs the upstream image
`ghcr.io/sagernet/sing-box` v1.14.10, pinned by digest, on the user's own Fly account; it is never built into satmux-flight's image.
Its source and licence are at the link above.

## hiddify/hiddify-app (GPL-3.0), not included

`client = hiddify` runs the user's own installed [Hiddify](https://github.com/hiddify/hiddify-app) (its app, or its core
or `HiddifyCli`) as a separate program, and imports a profile by link. Hiddify is never part of this repository or of a
satmux-flight release, and satmux-flight links none of its code. Its source and licence are at the link above.

## skip2/go-qrcode (MIT)

`phone profile --qr` draws its QR code with [skip2/go-qrcode](https://github.com/skip2/go-qrcode), a Go module that
is linked into the binary.
