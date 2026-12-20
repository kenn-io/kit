package a

import (
	"context"
	"net/http"
)

type DB struct{}

func Open(dir string) (*DB, error) { return &DB{}, nil }
func (*DB) Close() error           { return nil }

type Server struct {
	db   *DB
	dir  string
	mux  *http.ServeMux
	done chan struct{}
}

func NewServer(db *DB) *Server                    { return &Server{db: db} }
func (*Server) Close()                            {}
func (*Server) Serve(ctx context.Context, db *DB) {}
func (*Server) Publish(path string) error         { return nil }
func (*Server) Handle(h func())                   {}

type Proxy struct{ upstream string }

func (*Proxy) Close() error { return nil }

var Home string
