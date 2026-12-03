package a

import (
	"errors"
	"fmt"
	"io"
	"log"
	structured "log/slog"
)

type logger = structured.Logger
type sink[T any] struct{}

func (sink[T]) Error(string, ...any) {}

var errPublic = errors.New("request failed")

func dropped[T any](s *logger, err error, value T) error {
	if err != nil { // want "return or wrap err"
		s.Error("read", "error", err, "value", value)
		return nil
	}
	return nil
}

func methodValue(s *logger, jobs []func() error) error {
	write := s.Error
	for _, job := range jobs {
		err := job()
		if err != nil { // want "return or wrap err"
			write("read", "error", err)
			continue
		}
	}
	return nil
}

func stopped(jobs []func() error) error {
	for _, job := range jobs {
		if err := job(); err != nil { // want "return or wrap err"
			log.Print(err)
			break
		}
	}
	return nil
}

func printed(err error) error {
	if err != nil { // want "return or wrap err"
		log.Printf("read: %s", err.Error())
		return nil
	}
	return nil
}

func bare(run func() error) (n int, err error) {
	if failure := run(); failure != nil { // want "return or wrap failure"
		log.Print(failure)
		return
	}
	return 1, nil
}

func ranged(failures []error) error {
	for _, err := range failures {
		if err != nil { // want "return or wrap err"
			log.Print(err)
			continue
		}
	}
	return nil
}

// The branch sets the named result, so the caller gets an error.
func replaced(run func() error) (err error) {
	if failure := run(); failure != nil {
		log.Print(failure)
		err = errPublic
		return
	}
	return nil
}

// A function with no error result has nowhere else to send the error.
func handler(w io.Writer, read func() error) {
	if err := read(); err != nil {
		structured.Error("read", "error", err)
		fmt.Fprint(w, "internal error")
		return
	}
}

func worker(jobs <-chan func() error) {
	for job := range jobs {
		if err := job(); err != nil {
			log.Printf("job: %v", err)
			continue
		}
	}
}

// The literal decides, not the function around it.
func closures(run func() error, group func(func() error)) error {
	go func() {
		if err := run(); err != nil {
			log.Print(err)
			return
		}
	}()
	group(func() error {
		if err := run(); err != nil { // want "return or wrap err"
			log.Print(err)
			return nil
		}
		return nil
	})
	return nil
}

// The caller still learns of the failure.
func sanitized(err error) error {
	if err != nil {
		log.Print(err)
		return errPublic
	}
	return nil
}

// A retry loop that gives up with an error still reports the failure.
func retried(attempt func() error) error {
	for range 3 {
		if err := attempt(); err != nil {
			log.Print(err)
			continue
		}
		return nil
	}
	return errPublic
}

func abandoned(attempt func() error) error {
	for range 3 {
		if err := attempt(); err != nil {
			log.Print(err)
			break
		}
	}
	return fmt.Errorf("gave up")
}

// A deferred handler can replace the nil error the branch returns.
func rewritten(run func() error) (err error) {
	failed := false
	defer func() {
		if failed {
			err = errPublic
		}
	}()
	if failure := run(); failure != nil {
		log.Print(failure)
		failed = true
		return nil
	}
	return nil
}

func rewrittenAfterLoop(jobs []func() error) (err error) {
	failed := false
	defer func() {
		if failed {
			err = errPublic
		}
	}()
	for _, job := range jobs {
		if failure := job(); failure != nil {
			log.Print(failure)
			failed = true
			continue
		}
	}
	return nil
}

// A labeled branch jumps past the return after the innermost loop.
func labeled(groups [][]func() error) error {
outer:
	for _, jobs := range groups {
		for _, job := range jobs {
			if err := job(); err != nil {
				log.Print(err)
				break outer
			}
		}
		return nil
	}
	return errPublic
}

func retriedLabeled(attempts [][]func() error) error {
retry:
	for _, round := range attempts {
		for _, attempt := range round {
			if err := attempt(); err != nil {
				log.Print(err)
				continue retry
			}
		}
		return nil
	}
	return errPublic
}

// Code between the loop and the return could still report the failure.
func tallied(jobs []func() error, failed *int) error {
	for _, job := range jobs {
		if err := job(); err != nil {
			log.Print(err)
			continue
		}
	}
	if *failed > 0 {
		return errPublic
	}
	return nil
}

// A bare return yields whatever the named result already holds.
func earlier(prepare, run func() error) (err error) {
	err = prepare()
	if failure := run(); failure != nil {
		log.Print(failure)
		return
	}
	return
}

// The last error outlives the loop and is returned after it.
func retry(attempt func() error) error {
	var lastErr error
	for range 3 {
		if lastErr = attempt(); lastErr != nil {
			structured.Warn("attempt failed", "error", lastErr)
			continue
		}
		return nil
	}
	return lastErr
}

// A deferred handler still sees the error after the early return.
func observed(run func() error, record func(error)) error {
	var err error
	defer func() { record(err) }()
	if err = run(); err != nil {
		log.Print(err)
		return nil
	}
	return nil
}

func forwarded(err error, ch chan error, save func(error), saved *error) error {
	if err != nil {
		structured.Error("read", "error", err)
		ch <- err
		return nil
	}
	if err != nil {
		log.Print(err)
		*saved = err
		return nil
	}
	if err != nil {
		log.Print(err)
		return fmt.Errorf("read: %w", err)
	}
	if err != nil {
		log.Print(err)
		save(err)
		return nil
	}
	if err != nil {
		sink[int]{}.Error("read", err)
		return nil
	}
	return nil
}

func changed(err error, other func(...any)) error {
	write := log.Print
	write = other
	if err != nil {
		write(err)
		return nil
	}
	return nil
}

func named() (err error) {
	if err != nil {
		log.Print(err)
		return
	}
	return nil
}

func cleared(err error) error {
	if err != nil { // want "return or wrap err"
		log.Print(err)
		err = nil
		return nil
	}
	return err
}

func attributes(err error) error {
	if err != nil { // want "return or wrap err"
		structured.Error("read", structured.Any("cause", err))
		return nil
	}
	if err != nil { // want "return or wrap err"
		structured.Error("read", structured.String("cause", err.Error()))
		return nil
	}
	if err != nil { // want "return or wrap err"
		structured.Error("read", structured.Group("details", structured.Any("cause", err)))
		return nil
	}
	return nil
}

func messages(err error) error {
	if err != nil { // want "return or wrap err"
		log.Print("read: " + err.Error())
		return nil
	}
	if err != nil { // want "return or wrap err"
		log.Print(fmt.Sprintf("read: %v", err))
		return nil
	}
	return nil
}

// A message or attribute that goes elsewhere carries the error with it.
func kept(err error, save func(string), keep func(structured.Attr)) error {
	if err != nil {
		log.Print("read failed")
		save("read: " + err.Error())
		return nil
	}
	if err != nil {
		log.Print("read failed")
		keep(structured.Any("cause", err))
		return nil
	}
	return nil
}
