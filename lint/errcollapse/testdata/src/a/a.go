package a

import "errors"

type failure = error

var errInvalid = errors.New("invalid")

func missing[T any](items []T, problem failure) bool {
	if problem != nil || len(items) == 0 { // want "handle problem in its own branch first"
		return true
	}
	return false
}

func skip(empty bool, readers []func() error) {
	for _, read := range readers {
		err := read()
		if empty || nil != err { // want "handle err in its own branch first"
			continue
		}
	}
}

func stop(readers []func() (int, error)) {
	for _, read := range readers {
		n, err := read()
		if err != nil || n == 0 { // want "handle err in its own branch first"
			break
		}
	}
}

// A range loop makes a new error for each iteration.
func ranged(failures []error, empty bool) {
	for _, err := range failures {
		if err != nil || empty { // want "handle err in its own branch first"
			continue
		}
	}
}

// A break ends the loop and its header variables with it. After a continue
// the loop's own statements read them again.
func header(read func() (int, error)) {
	for n, err := read(); ; n, err = read() {
		if err != nil || n == 0 { // want "handle err in its own branch first"
			break
		}
	}
	for n, err := read(); err == nil; n, err = read() {
		if err != nil || n == 0 {
			continue
		}
	}
}

// The error outlives the loop, so code after the loop can still return it.
func outlives(flags []bool, work func() error) error {
	var err error
	for _, skip := range flags {
		if err != nil || skip {
			continue
		}
		err = work()
	}
	return err
}

func outlivesNamed(flags []bool, work func() error) (err error) {
	for _, done := range flags {
		if err != nil || done {
			break
		}
		err = work()
	}
	return
}

// A break inside a switch leaves only the switch.
func switched(kind int, read func() (int, error)) error {
	n, err := read()
	switch kind {
	case 1:
		if err != nil || n == 0 {
			break
		}
	}
	return err
}

func keep(err error, empty bool) error {
	if err != nil || empty {
		return err
	}
	if err != nil && empty {
		return nil
	}
	var ptr *int
	if ptr != nil || empty {
		return nil
	}
	return nil
}

func named(empty bool) (err error) {
	if err != nil || empty {
		return
	}
	return nil
}

func shadow(err error, empty bool) {
	if err != nil || empty { // want "handle err in its own branch first"
		if err := "other"; err == "" {
			print(err)
		}
		return
	}
}

func captured(empty bool, read func() error) error {
	var err error
	func() {
		err = read()
		if err != nil || empty {
			return
		}
	}()
	return err
}

// A deferred handler still sees the error after the early return.
func observed(empty bool, read func() error, record func(error)) bool {
	var err error
	defer func() { record(err) }()
	err = read()
	if err != nil || empty {
		return false
	}
	return true
}

// A closure that only assigns the error does not handle it.
func assignedByClosure(empty bool, work func() error) bool {
	var err error
	attempt := func() { err = work() }
	attempt()
	if err != nil || empty { // want "handle err in its own branch first"
		return false
	}
	return true
}

func repeated(err error, empty bool) error {
	if err != nil || empty || err != nil {
		return err
	}
	return nil
}

func twoErrors(first, second, third error, flush func() error) {
	if first != nil || second != nil {
		return
	}
	if first != nil || flush() != nil {
		return
	}
	if first != nil || second != nil || third != nil {
		return
	}
	if first != nil || (second != nil || third != nil) {
		return
	}
}

func chains(parse func() (int, error), a, b bool) int {
	n, err := parse()
	if err != nil || n < 0 || n > 10 { // want "handle err in its own branch first"
		return 0
	}
	if a || b || err != nil { // want "handle err in its own branch first"
		return 0
	}
	if a || (err != nil || b) { // want "handle err in its own branch first"
		return 0
	}
	return n
}

func oneOfTwo(readErr, closeErr error, empty bool) error {
	if readErr != nil || closeErr != nil || empty { // want "handle closeErr in its own branch first"
		return readErr
	}
	return nil
}

// nilerr reports a nil error result, so this check leaves it alone.
func swallowed(parse func() (int, error)) (int, error) {
	n, err := parse()
	if err != nil || n < 0 {
		return 0, nil
	}
	return n, nil
}

func replaced(parse func() (int, error)) (int, error) {
	n, err := parse()
	if err != nil || n < 0 { // want "handle err in its own branch first"
		return 0, errInvalid
	}
	return n, nil
}

func overwritten(parse func() (int, error)) bool {
	n, err := parse()
	if err != nil || n < 0 { // want "handle err in its own branch first"
		err = nil
		return false
	}
	if err != nil || n > 10 { // want "handle err in its own branch first"
		(err) = nil
		return false
	}
	return err == nil
}

type state struct{ err error }

// Field errors are outside this check.
func field(s state, empty bool) bool {
	if s.err != nil || empty {
		return false
	}
	return true
}
