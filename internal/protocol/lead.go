package protocol

const (
	HeaderLeadSource      = "X-Swarx-Lead-Source"
	HeaderInteractiveUser = "X-Swarx-Interactive-User"
)

type TakeoverRequest struct {
	ExpectedOwner *string `json:"expected_owner"`
}
