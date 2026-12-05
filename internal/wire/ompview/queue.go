package ompview

type QueueKind string

const (
	QueueSteering  QueueKind = "steering"
	QueueFollowUp  QueueKind = "followUp"
	QueueInterrupt QueueKind = "interrupt"
)

type QueueMode string

const (
	QueueAll        QueueMode = "all"
	QueueOneAtATime QueueMode = "one-at-a-time"
	QueueImmediate  QueueMode = "immediate"
	QueueWait       QueueMode = "wait"
)

type QueueView struct {
	Revision      uint64    `json:"revision"`
	Steering      []string  `json:"steering"`
	FollowUp      []string  `json:"followUp"`
	LiveSteered   int       `json:"liveSteered"`
	SteeringMode  QueueMode `json:"steeringMode"`
	FollowUpMode  QueueMode `json:"followUpMode"`
	InterruptMode QueueMode `json:"interruptMode"`
}

type QueueSteerRequest struct {
	Message string       `json:"message"`
	Images  []MediaImage `json:"images,omitempty"`
}

type QueueEditRequest struct {
	Revision uint64    `json:"revision"`
	Queue    QueueKind `json:"queue"`
	Position int       `json:"position"` // One-based position in this snapshot, including live entries.
}

type QueueEditResult struct {
	Applied bool `json:"applied"`
}

type QueueModeRequest struct {
	Queue QueueKind `json:"queue"`
	Mode  QueueMode `json:"mode"`
}

type QueueRestored struct {
	Messages      []string `json:"messages"`
	TextFile      string   `json:"textFile,omitempty"`
	Attachments   []string `json:"attachments,omitempty"`
	ImagesDropped bool     `json:"imagesDropped,omitempty"`
	Truncated     bool     `json:"truncated,omitempty"`
}
