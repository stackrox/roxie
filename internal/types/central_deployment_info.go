package types

// CentralDeploymentInfo holds the state of a Central deployment.
type CentralDeploymentInfo struct {
	Endpoint    string
	Namespace   string // Namespace in which Central is deployed.
	Username    string
	Password    string
	KubeContext string
	Exposure    Exposure
	CACertFile  string
	HAProxyPort int // If positive, HAProxy was started and listens on that port.
}
