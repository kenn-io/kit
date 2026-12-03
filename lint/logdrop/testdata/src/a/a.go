package a

import (
	"fmt"
	"log"
	structured "log/slog"
)

type logger = structured.Logger
type sink[T any] struct{}

func (sink[T]) Error(string, ...any) {}

func dropped[T any](s *logger, err error, value T) error {
	if err != nil { // want "return or wrap err"
		s.Error("read", "error", err, "value", value)
		return nil
	}
	return nil
}

func methodValue(s *logger, err error) {
	write := s.Error
	for {
		if err != nil { // want "return or wrap err"
			write("read", "error", err)
			continue
		}
		break
	}
}

func printed(err error) {
	if err != nil { // want "return or wrap err"
		log.Printf("read: %s", err.Error())
		return
	}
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

func changed(err error, other func(...any)) {
	write := log.Print
	write = other
	if err != nil {
		write(err)
		return
	}
}

func named() (err error) {
	if err != nil {
		log.Print(err)
		return
	}
	return nil
}

func attribute(err error) {
	if err != nil { // want "return or wrap err"
		structured.Error("read", structured.Any("cause", err))
		return
	}
}
