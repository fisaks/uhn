# mbserver (vendored)

Copy of `github.com/womat/mbserver` v0.0.7 (MIT, see `LICENSE`; a fork of
`github.com/tbrandon/mbserver`, © 2017 Tyler Brandon), without its tests.

Used only by the dev Modbus simulator (`internal/simulator`, `cmd/tools/mb-sim`). It is copied here
because upstream later removed the public `Devices` map the simulator relies on, and a dependency of
v0.0.7 (`womat/framereader`) was deleted from GitHub and the Go proxy.

The code is unmodified.
