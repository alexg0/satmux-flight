#!/usr/bin/env python3
# Stand-in for the relay binary: listens on the --listen port. args: relay --listen :PORT
# Written in Python (not exec'd from sh) so its command line keeps "relay --listen", as the real binary's does.
import http.server, os, socketserver, sys
port = int(sys.argv[3].lstrip(":"))
# A test that must clean this process up names a file here; the relay writes its own pid there, so the test
# never depends on the product having recorded it.
if os.environ.get("FAKE_RELAY_OWN_PID"):
    open(os.environ["FAKE_RELAY_OWN_PID"], "w").write(str(os.getpid()))
socketserver.TCPServer.allow_reuse_address = True
http.server.HTTPServer(("127.0.0.1", port), http.server.BaseHTTPRequestHandler).serve_forever()
