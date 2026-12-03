package allowed

import (
	"net/http"
	"time"
)

var client = http.Client{Timeout: time.Second}
