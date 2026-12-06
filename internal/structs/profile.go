package structs

const (
	ProfileSpam = "spam"
	ProfilePass = "pass"
)

type Profile struct {
	Bio    string `json:"bio,omitempty"`
	Title  string `json:"channel_title,omitempty"`
	Post   string `json:"latest_channel_post,omitempty"`
	Avatar *Image `json:"-"`
}

type ProfileAssessment struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
}
