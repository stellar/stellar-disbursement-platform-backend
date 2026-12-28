package message

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_message_Validate(t *testing.T) {
	testCases := []struct {
		name          string
		messengerType MessengerType
		message       Message
		wantErr       error
	}{
		// SMS types
		{
			name:          "SMS types need a non-empty phone number",
			messengerType: MessengerTypeTwilioSMS,
			message:       Message{},
			wantErr:       fmt.Errorf("invalid message: phone number cannot be empty"),
		},
		{
			name:          "SMS types need a valid phone number",
			messengerType: MessengerTypeTwilioSMS,
			message:       Message{ToPhoneNumber: "invalid-phone"},
			wantErr:       fmt.Errorf("invalid message: the provided phone number is not a valid E.164 number"),
		},
		{
			name:          "[sms] message cannot be empty",
			messengerType: MessengerTypeTwilioSMS,
			message:       Message{ToPhoneNumber: "+14152111111", Body: "   "},
			wantErr:       fmt.Errorf("message is empty"),
		},
		{
			name:          "[sms] all fields are present for Twilio 🎉",
			messengerType: MessengerTypeTwilioSMS,
			message:       Message{ToPhoneNumber: "+14152111111", Body: "foo bar"},
			wantErr:       nil,
		},
		{
			name:          "[sms] all fields are present for AWS SNS 🎉",
			messengerType: MessengerTypeAWSSMS,
			message:       Message{ToPhoneNumber: "+14152111111", Body: "foo bar"},
			wantErr:       nil,
		},
		// Email types
		{
			name:          "Email types need a non-empty email address",
			messengerType: MessengerTypeAWSEmail,
			message:       Message{},
			wantErr:       fmt.Errorf("invalid e-mail: invalid email format: email field is required"),
		},
		{
			name:          "Email types need a valid email address",
			messengerType: MessengerTypeAWSEmail,
			message:       Message{ToEmail: "invalid-email"},
			wantErr:       fmt.Errorf("invalid e-mail: invalid email format: the email address provided is not valid"),
		},
		{
			name:          "Email types need a title",
			messengerType: MessengerTypeAWSEmail,
			message:       Message{ToEmail: "foo@test.com", Title: "   "},
			wantErr:       fmt.Errorf("invalid e-mail: title is empty"),
		},
		{
			name:          "[sms] message cannot be empty",
			messengerType: MessengerTypeAWSEmail,
			message:       Message{ToEmail: "foo@test.com", Title: "My title"},
			wantErr:       fmt.Errorf("message is empty"),
		},
		{
			name:          "[email] all fields are present for AWS email 🎉",
			messengerType: MessengerTypeAWSEmail,
			message:       Message{ToEmail: "foo@test.com", Title: "My title", Body: "foo bar"},
			wantErr:       nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.message.ValidateFor(tc.messengerType)
			if tc.wantErr != nil {
				require.EqualError(t, err, tc.wantErr.Error())
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestMessage_SupportedChannels(t *testing.T) {
	testCases := []struct {
		name         string
		message      Message
		wantChannels []MessageChannel
	}{
		{
			name:         "sms only",
			message:      Message{ToPhoneNumber: "+14152111111", Body: "Hello"},
			wantChannels: []MessageChannel{MessageChannelSMS},
		},
		{
			name:         "e-mail only",
			message:      Message{ToEmail: "test@example.com", Title: "Test", Body: "Hello"},
			wantChannels: []MessageChannel{MessageChannelEmail},
		},
		{
			name:         "both sms and e-mail",
			message:      Message{ToPhoneNumber: "+14152111111", ToEmail: "test@example.com", Title: "Test", Body: "Hello"},
			wantChannels: []MessageChannel{MessageChannelSMS, MessageChannelEmail},
		},
		{
			name:         "neither sms nor e-mail",
			message:      Message{Body: "Hello"},
			wantChannels: []MessageChannel{},
		},
		{
			name:         "invalid phone number",
			message:      Message{ToPhoneNumber: "invalid", ToEmail: "test@example.com", Title: "Test", Body: "Hello"},
			wantChannels: []MessageChannel{MessageChannelEmail},
		},
		{
			name:         "invalid email",
			message:      Message{ToPhoneNumber: "+14152111111", ToEmail: "invalid", Title: "Test", Body: "Hello"},
			wantChannels: []MessageChannel{MessageChannelSMS},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			gotChannels := tc.message.SupportedChannels()
			require.ElementsMatch(t, tc.wantChannels, gotChannels)
		})
	}
}

func TestMessage_String(t *testing.T) {
	testCases := []struct {
		name               string
		message            Message
		wantRepresentation string
		wantAbsent         []string
	}{
		{
			name:               "all fields present",
			message:            Message{Type: MessageTypeReceiverInvitation, ToPhoneNumber: "+14152111111", ToEmail: "test@example.com", Title: "Test Title", Body: "Hello, World!"},
			wantRepresentation: "Message{Type: receiver_invitation, ToPhoneNumber: +14...111, ToEmail: tes...com}",
		},
		{
			name:               "only phone number",
			message:            Message{ToPhoneNumber: "+14152111111", Body: "Hello"},
			wantRepresentation: "Message{Type: , ToPhoneNumber: +14...111, ToEmail: }",
		},
		{
			name:               "only email",
			message:            Message{ToEmail: "test@example.com", Title: "Test", Body: "Hello"},
			wantRepresentation: "Message{Type: , ToPhoneNumber: , ToEmail: tes...com}",
		},
		{
			name:               "empty message",
			message:            Message{},
			wantRepresentation: "Message{Type: , ToPhoneNumber: , ToEmail: }",
		},
		{
			name:               "long fields",
			message:            Message{ToPhoneNumber: "+14152111111", ToEmail: "very.long.email@example.com", Title: "This is a very long title", Body: "This is a very long message that should be truncated"},
			wantRepresentation: "Message{Type: , ToPhoneNumber: +14...111, ToEmail: ver...com}",
		},
		{
			name:               "OTP message does not print the OTP",
			message:            Message{Type: MessageTypeReceiverOTP, ToEmail: "receiver@example.com", Title: "Your One-Time Password: 291593", Body: "291593 is your MyOrg verification code."},
			wantRepresentation: "Message{Type: receiver_otp, ToPhoneNumber: , ToEmail: rec...com}",
			wantAbsent:         []string{"291593", "291...", "...593"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			gotRepresentation := tc.message.String()
			require.Equal(t, tc.wantRepresentation, gotRepresentation)
			for _, s := range tc.wantAbsent {
				require.NotContains(t, gotRepresentation, s)
			}
		})
	}
}

func Test_MessageType_IsTrustedHTMLBody(t *testing.T) {
	trusted := []MessageType{MessageTypeUserForgotPassword, MessageTypeUserMFA, MessageTypeUserInvitation}
	untrusted := []MessageType{MessageTypeReceiverInvitation, MessageTypeReceiverOTP, MessageType(""), MessageType("something_new")}
	for _, mt := range trusted {
		require.True(t, mt.IsTrustedHTMLBody(), "%s should be trusted HTML", mt)
	}
	for _, mt := range untrusted {
		require.False(t, mt.IsTrustedHTMLBody(), "%s must not be trusted (escaped by default)", mt)
	}
}
