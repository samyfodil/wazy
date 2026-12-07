package wasip3

// sockErrnos is empty on Plan 9, which reports network errors as strings:
// they come back as error-code::other with the message.
var sockErrnos []struct {
	err  error
	code uint32
}
