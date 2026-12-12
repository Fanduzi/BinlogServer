package api

import (
	"errors"
	"strconv"
)

const maxReplayLimit = 100000

var errInvalidReplayLimit = errors.New("invalid limit: must be a positive integer")

// parseReplayLimitValues requires a single plain base-10 positive integer
// matching ^[1-9][0-9]*$ within [1, maxReplayLimit]. Repeated query params,
// leading signs/zeros, whitespace, and oversized integers are rejected.
func parseReplayLimitValues(rawList []string) (int, error) {
	if len(rawList) != 1 {
		return 0, errInvalidReplayLimit
	}
	raw := rawList[0]
	if len(raw) == 0 || raw[0] < '1' || raw[0] > '9' {
		return 0, errInvalidReplayLimit
	}
	for i := 1; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, errInvalidReplayLimit
		}
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit < 1 || limit > maxReplayLimit {
		return 0, errInvalidReplayLimit
	}
	return limit, nil
}
