package main

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"runtime/debug"
	"time"

	"go.kenn.io/kit/provenance"
)

// The bundle workflow stamps these. Developer builds have no distribution.
var bundleVersion, bundleDistribution string

func writeVersion(w io.Writer) error {
	info := provenance.Info{
		SchemaVersion: provenance.SchemaVersion,
		Version:       bundleVersion,
		Distribution:  bundleDistribution,
	}
	// Use the revision recorded by go build -buildvcs, not the local
	// checkout. Its timestamp describes the source, not the build.
	if build, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range build.Settings {
			switch setting.Key {
			case "vcs.revision":
				info.Commit = setting.Value
			case "vcs.time":
				source, err := time.Parse(time.RFC3339, setting.Value)
				if err != nil {
					return fmt.Errorf("parse source time: %w", err)
				}
				info.SourceTime = source
			}
		}
	}
	return json.MarshalWrite(w, info)
}
