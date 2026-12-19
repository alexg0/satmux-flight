#!/usr/bin/env python3
# Stand-in for the relay binary: listens on the --listen port. args: relay --listen :PORT
# Written in Python (not exec'd from sh) so its command line keeps "relay --listen", as the real binary's does.
import http.server, socketserver, sys
port = int(sys.argv[3].lstrip(":"))
socketserver.TCPServer.allow_reuse_address = True
http.server.HTTPServer(("127.0.0.1", port), http.server.BaseHTTPRequestHandler).serve_forever()
