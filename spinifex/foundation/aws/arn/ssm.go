package arn

import (
	"fmt"
	"strings"
)

// FormatSSMParameter builds arn:aws:ssm:<region>:<account>:parameter/<name>.
// A leading slash on name is dropped, as in AWS, so /Dev/db and the root name
// db give parameter/Dev/db and parameter/db.
func FormatSSMParameter(region, accountID, name string) string {
	return fmt.Sprintf("arn:aws:ssm:%s:%s:parameter/%s", region, accountID, strings.TrimPrefix(name, "/"))
}
