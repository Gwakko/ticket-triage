package port

// Role is the access role of an API key.
type Role string

// Roles of API keys.
const (
	RoleIntake   Role = "intake"
	RoleReviewer Role = "reviewer"
)

// Actor identifies the API key behind a request. Use cases receive it as an input field.
type Actor struct {
	KeyName string
	Role    Role
}
