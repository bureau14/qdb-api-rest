package httpapi

import (
	"mime"
	"strconv"
	"strings"

	"github.com/bureau14/qdb-api-rest/internal/encoding"
)

// encoders maps each media type the query endpoint serves to its encoder.
var encoders = map[string]encoding.Encoder{
	encoding.JSONContentType:   encoding.JSON{},
	encoding.NDJSONContentType: encoding.NDJSON{},
	encoding.CSVContentType:    encoding.CSV{},
	encoding.ArrowContentType:  encoding.Arrow{},
}

// parseAccept returns the names an Accept or Accept-Encoding header lists,
// in lower case and in the client's order. It leaves out an entry with a
// weight of zero, by which a client rules the name out, and an entry that
// does not parse.
func parseAccept(header string) []string {
	var names []string
	for entry := range strings.SplitSeq(header, ",") {
		// A content coding such as gzip has no slash, and ParseMediaType
		// accepts a name without one.
		name, params, err := mime.ParseMediaType(entry)
		// An entry with a malformed parameter is skipped even when its name is
		// readable, because the client may have ruled the name out, as in
		// gzip;q=0;foo.
		if err != nil {
			continue
		}
		// Zero is the one weight that is read, because RFC 9110 gives it the
		// meaning "not acceptable". An absent weight does not parse as a
		// number and rules nothing out.
		if q, err := strconv.ParseFloat(params["q"], 64); err == nil && q == 0 {
			continue
		}
		names = append(names, name)
	}
	return names
}

// negotiate picks the encoder for an Accept header: the first acceptable
// media type that an encoder writes. An absent header and no match mean JSON,
// and a wildcard such as */* matches no encoder.
func negotiate(accept string) encoding.Encoder {
	for _, mt := range parseAccept(accept) {
		if e, ok := encoders[mt]; ok {
			return e
		}
	}
	return encoding.JSON{}
}
