package protocol

const (
	HeaderLeadSource      = "X-Swarx-Lead-Source"
	HeaderInteractiveUser = "X-Swarx-Interactive-User"
	HeaderTabID           = "X-Swarx-Tab-Id"
)

type TakeoverRequest struct {
	ExpectedOwner *string `json:"expected_owner"`
}
