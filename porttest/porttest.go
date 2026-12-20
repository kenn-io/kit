// Package porttest provides local addresses for network tests.
package porttest

// RefusedAddr returns a loopback TCP address that refuses connections.
//
// Don't get one by listening on port 0 and closing the listener: the system can
// hand that port to a server in a test running alongside, which then answers.
// Port 1 is far below the range handed out to listeners that ask for any free
// port. Nothing normally listens there, but the port isn't reserved: a process
// that does (on Windows, no privileges are needed) will answer.
func RefusedAddr() string {
	return "127.0.0.1:1"
}
