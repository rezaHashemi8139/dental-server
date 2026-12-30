package provider

// Substitute is a company that answers chats for nothing with models that another company
// sells. It is asked first, and the other one when it fails.
type Substitute interface {
	Chatter
	// Offers reports whether a chat with this model may be tried now. After a failure it says no
	// for a while, so that not every request waits for the next one.
	Offers(model string) bool
}
