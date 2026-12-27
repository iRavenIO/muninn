// Package domain holds the types and rules of Muninn that touch neither a store nor HTTP.
package domain

import "github.com/iRavenIO/odin/pkg/errs"

// Muninn's codes. The codes every product shares, among them
// version_conflict, are registered by errs itself.
func init() {
	errs.Register("space_not_found", 404, "There is no such space, or the caller may not see it.")
	errs.Register("space_not_made", 503, "The space could not be made. An administrator has been told. Try again later.")
	errs.Register("space_not_opened", 409, "The space cannot be opened: its key is missing. Nothing was changed, and an administrator has been told.")
	errs.Register("file_not_found", 404, "There is no such file, or the caller may not see it.")
	errs.Register("space_full", 413, "The space is full.")
	errs.Register("segments_full", 413, "The collection has taken as many separate uploads as it can. Upload more items at once, into a new collection.")
	errs.Register("file_too_large", 413, "The file is too large.")
	errs.Register("path_invalid", 400, "The path is not allowed.")
	errs.Register("sql_refused", 400, "The statement is not allowed.")
	errs.Register("sql_timeout", 408, "The statement took too long and was stopped.")
	errs.Register("dimension_mismatch", 400, "The vector has the wrong length.")
	errs.Register("embed_unavailable", 409, "This needs an embedding name, and none can be used.")
	errs.Register("changes_gone", 410, "These changes are gone. Begin again from the listing.")
	errs.Register("consent_needed", 403, "The user has not allowed this.")
	errs.Register("in_use", 409, "This is in use and cannot be deleted.")
	errs.Register("upgrade_running", 409, "The installation is being upgraded. Do this again when the upgrade has finished.")
	errs.Register("content_closed", 403, "Members may not open a user's content.")
}
