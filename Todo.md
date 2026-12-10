# Todo List

* [X] Test all docker configurations
* [X] Add Rest api to rtu simulator
* [X] Create test framework
* [X] Add write messages handling to edge
* [ ] Port the Modbus simulator off the vendored `internal/simulator/mbserver` (copy of womat/mbserver v0.0.7, has a data race between the server and the REST/profile writers). Option: keep own register storage with a mutex and use `mbserver` v0.4+ `RegisterFunctionHandler` for function codes 1-6, 15, 16. Low priority, dev-only tool.
