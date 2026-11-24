package structs

type ProfileChannel struct {
	Title string `json:"channel_title,omitempty"`
	Post  string `json:"latest_channel_post,omitempty"`
}
