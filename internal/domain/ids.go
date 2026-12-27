package domain

// The prefixes of the ids Muninn names things with. A user space has no id of its own: it
// is named by its user's id, whose prefix is Heimdall's.
const (
	TenantPrefix = "tnt"
	UserPrefix   = "usr"
	SpacePrefix  = "spc"
	FilePrefix   = "fil"
	GrantPrefix  = "grt" // a request of a member, and the consent it becomes
	RecordPrefix = "acc" // one access record

	TemplatePrefix   = "tpl"
	CollectionPrefix = "col"
	MemoryPrefix     = "mem" // an item of the memory
)
