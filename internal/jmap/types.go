package jmap

import "encoding/json"

const (
	CapabilityCore = "urn:ietf:params:jmap:core"
	CapabilityMail = "urn:ietf:params:jmap:mail"
)

// Session represents a JMAP Session object (RFC 8620 Section 2).
type Session struct {
	Capabilities    map[string]json.RawMessage `json:"capabilities"`
	Accounts        map[string]Account         `json:"accounts"`
	PrimaryAccounts map[string]string          `json:"primaryAccounts"`
	Username        string                     `json:"username"`
	APIURL          string                     `json:"apiUrl"`
	DownloadURL     string                     `json:"downloadUrl"`
	UploadURL       string                     `json:"uploadUrl"`
	EventSourceURL  string                     `json:"eventSourceUrl"`
	State           string                     `json:"state"`
}

// Account represents a JMAP Account inside a Session object.
type Account struct {
	Name                string                     `json:"name"`
	IsPersonal          bool                       `json:"isPersonal"`
	IsReadOnly          bool                       `json:"isReadOnly"`
	AccountCapabilities map[string]json.RawMessage `json:"accountCapabilities"`
}

// Request represents a JMAP API request payload (RFC 8620 Section 3.3).
type Request struct {
	Using       []string     `json:"using"`
	MethodCalls []Invocation `json:"methodCalls"`
}

// Response represents a JMAP API response payload (RFC 8620 Section 3.4).
type Response struct {
	MethodResponses []Invocation `json:"methodResponses"`
	SessionState    string       `json:"sessionState"`
}

// Invocation is a JMAP 3-tuple: [methodName, argumentsObject, callId].
type Invocation struct {
	Name   string
	Args   any
	CallID string
}

// MarshalJSON encodes Invocation as a 3-element JSON array.
func (inv Invocation) MarshalJSON() ([]byte, error) {
	return json.Marshal([]any{inv.Name, inv.Args, inv.CallID})
}

// UnmarshalJSON decodes a 3-element JSON array into Invocation with Args as json.RawMessage.
func (inv *Invocation) UnmarshalJSON(data []byte) error {
	var raw [3]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if err := json.Unmarshal(raw[0], &inv.Name); err != nil {
		return err
	}
	inv.Args = raw[1]
	if err := json.Unmarshal(raw[2], &inv.CallID); err != nil {
		return err
	}
	return nil
}

// ResultReference represents a JMAP back-reference (RFC 8620 Section 3.7).
type ResultReference struct {
	ResultOf string `json:"resultOf"`
	Name     string `json:"name"`
	Path     string `json:"path"`
}

// MethodError represents a JMAP method-level error response (RFC 8620 Section 3.6.2).
type MethodError struct {
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
}

// Mailbox represents a JMAP Mailbox object (RFC 8621 Section 2).
type Mailbox struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	ParentID      *string `json:"parentId"`
	Role          *string `json:"role"`
	SortOrder     int     `json:"sortOrder"`
	TotalEmails   int     `json:"totalEmails"`
	UnreadEmails  int     `json:"unreadEmails"`
	TotalThreads  int     `json:"totalThreads"`
	UnreadThreads int     `json:"unreadThreads"`
}

// MailboxGetResponse represents a Mailbox/get response.
type MailboxGetResponse struct {
	AccountID string    `json:"accountId"`
	State     string    `json:"state"`
	List      []Mailbox `json:"list"`
	NotFound  []string  `json:"notFound"`
}

// Filter is implemented by FilterOperator and FilterCondition.
type Filter interface {
	isJMAPFilter()
}

// FilterOperator represents a JMAP FilterOperator (RFC 8620 Section 5.5).
type FilterOperator struct {
	Operator   string   `json:"operator"`
	Conditions []Filter `json:"conditions"`
}

func (FilterOperator) isJMAPFilter() {}

// FilterCondition represents a strictly typed JMAP Email FilterCondition (RFC 8621 Section 4.4.1).
// Note: inMailboxOtherThan is intentionally omitted so caller filters can never reference it.
type FilterCondition struct {
	InMailbox     string `json:"inMailbox,omitempty"`
	Text          string `json:"text,omitempty"`
	From          string `json:"from,omitempty"`
	To            string `json:"to,omitempty"`
	CC            string `json:"cc,omitempty"`
	Subject       string `json:"subject,omitempty"`
	Body          string `json:"body,omitempty"`
	HasAttachment *bool  `json:"hasAttachment,omitempty"`
	HasKeyword    string `json:"hasKeyword,omitempty"`
	NotKeyword    string `json:"notKeyword,omitempty"`
	Before        string `json:"before,omitempty"`
	After         string `json:"after,omitempty"`
}

func (FilterCondition) isJMAPFilter() {}

// Comparator represents a JMAP sort comparator.
type Comparator struct {
	Property    string `json:"property"`
	IsAscending bool   `json:"isAscending"`
}

// EmailQueryResponse represents an Email/query response.
type EmailQueryResponse struct {
	AccountID           string   `json:"accountId"`
	QueryState          string   `json:"queryState"`
	CanCalculateChanges bool     `json:"canCalculateChanges"`
	Position            int      `json:"position"`
	IDs                 []string `json:"ids"`
	Total               *int     `json:"total,omitempty"`
}

// EmailAddress represents a JMAP EmailAddress (RFC 8621 Section 4.1.2.3).
type EmailAddress struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email"`
}

// EmailBodyPart represents a JMAP EmailBodyPart (RFC 8621 Section 4.1.4).
type EmailBodyPart struct {
	PartID      string `json:"partId,omitempty"`
	BlobID      string `json:"blobId,omitempty"`
	Size        int64  `json:"size"`
	Name        string `json:"name,omitempty"`
	Type        string `json:"type,omitempty"`
	Charset     string `json:"charset,omitempty"`
	Disposition string `json:"disposition,omitempty"`
	CID         string `json:"cid,omitempty"`
}

// EmailBodyValue represents a JMAP EmailBodyValue (RFC 8621 Section 4.1.4).
type EmailBodyValue struct {
	Value             string `json:"value"`
	IsEncodingProblem bool   `json:"isEncodingProblem,omitempty"`
	IsTruncated       bool   `json:"isTruncated,omitempty"`
}

// Email represents a JMAP Email object (RFC 8621 Section 4.1).
type Email struct {
	ID            string                    `json:"id"`
	BlobID        string                    `json:"blobId,omitempty"`
	ThreadID      string                    `json:"threadId"`
	MailboxIDs    map[string]bool           `json:"mailboxIds"`
	Keywords      map[string]bool           `json:"keywords,omitempty"`
	Size          int64                     `json:"size"`
	ReceivedAt    string                    `json:"receivedAt"`
	SentAt        string                    `json:"sentAt,omitempty"`
	MessageID     []string                  `json:"messageId,omitempty"`
	InReplyTo     []string                  `json:"inReplyTo,omitempty"`
	References    []string                  `json:"references,omitempty"`
	From          []EmailAddress            `json:"from,omitempty"`
	To            []EmailAddress            `json:"to,omitempty"`
	CC            []EmailAddress            `json:"cc,omitempty"`
	ReplyTo       []EmailAddress            `json:"replyTo,omitempty"`
	Subject       string                    `json:"subject"`
	Preview       string                    `json:"preview,omitempty"`
	HasAttachment bool                      `json:"hasAttachment"`
	TextBody      []EmailBodyPart           `json:"textBody,omitempty"`
	HTMLBody      []EmailBodyPart           `json:"htmlBody,omitempty"`
	Attachments   []EmailBodyPart           `json:"attachments,omitempty"`
	BodyValues    map[string]EmailBodyValue `json:"bodyValues,omitempty"`
}

// EmailGetResponse represents an Email/get response.
type EmailGetResponse struct {
	AccountID string   `json:"accountId"`
	State     string   `json:"state"`
	List      []Email  `json:"list"`
	NotFound  []string `json:"notFound"`
}

// Thread represents a JMAP Thread object (RFC 8621 Section 3).
type Thread struct {
	ID       string   `json:"id"`
	EmailIDs []string `json:"emailIds"`
}

// ThreadGetResponse represents a Thread/get response.
type ThreadGetResponse struct {
	AccountID string   `json:"accountId"`
	State     string   `json:"state"`
	List      []Thread `json:"list"`
	NotFound  []string `json:"notFound"`
}

// SetError represents a JMAP SetError object (RFC 8620 Section 5.3).
type SetError struct {
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
}

// EmailSetResponse represents an Email/set response (RFC 8621 Section 4.6).
type EmailSetResponse struct {
	AccountID  string                     `json:"accountId"`
	OldState   string                     `json:"oldState,omitempty"`
	NewState   string                     `json:"newState,omitempty"`
	Updated    map[string]json.RawMessage `json:"updated,omitempty"`
	NotUpdated map[string]SetError        `json:"notUpdated,omitempty"`
}
