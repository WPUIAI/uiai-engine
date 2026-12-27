
// flexInt accepts JSON numbers or numeric strings. The WPUIAI AI Cloud REST
// layer returns PHP-typed values (e.g. "license_id":"86"), which otherwise
// fails to unmarshal into an int field and wrongly rejects valid licenses.
package auth

import "strconv"
import "strings"

type flexInt int

func (f *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), "\"")
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return err
	}
	*f = flexInt(v)
	return nil
}
