package tasks

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// send_payload frames one file on stderr. The last field belongs to the caller.
const hostPayloadScript = `send_payload() {
  sum=none
  if [ -f "$2" ]; then
    sum=$(sha256sum <"$2") || sum=failed
    { printf '\036graft-%s:%s\n' "$1" "$id"; cat -- "$2"; echo; } >&2
  fi
  printf '\036graft-%s-end:%s %s %s %s\n' "$1" "$id" "${sum%% *}" "$c" "$3" >&2
}
`

// hostPayload is a file a step on the host sent back.
type hostPayload struct {
	id   string // of this run, random
	data []byte
	// open: the stream is the payload's until its end.
	open, ended, foreign bool
	sum, exit, extra     string
}

// begin takes the id from the opening marker.
func (h *hostPayload) begin(id string) {
	h.foreign = h.foreign || id != h.id || h.open || h.ended
	h.data, h.open = nil, true
}

// end reads the closing marker.
func (h *hostPayload) end(line string) {
	h.foreign = h.foreign || h.ended || !h.open && !strings.HasPrefix(line, h.id+" none ")
	h.open, h.ended = false, true
	h.data = bytes.TrimSuffix(h.data, []byte("\n"))
	fields := append(strings.SplitN(line, " ", 4), "", "", "")
	h.foreign = h.foreign || fields[0] != h.id
	h.sum, h.exit, h.extra = fields[1], fields[2], fields[3]
}

// whole is nil when data is all that the step of this run, which ended with
// exit, wrote.
func (h *hostPayload) whole(exit int, what string) error {
	sum := sha256.Sum256(h.data)
	switch {
	case h.foreign:
		return errors.New("it is of another run")
	case !h.ended && !h.open:
		return errors.New("the host did not tell it")
	case h.sum == "none":
		return errors.New("the step wrote none")
	case !h.ended || h.sum != hex.EncodeToString(sum[:]):
		return errors.New("it is cut short or changed on the way")
	case h.exit != strconv.Itoa(exit):
		return fmt.Errorf("%s exited %s there, run exited %d", what, h.exit, exit)
	}
	return nil
}
