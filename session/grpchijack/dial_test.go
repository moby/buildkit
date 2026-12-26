package grpchijack

import (
	"errors"
	"io"
	"testing"

	controlapi "github.com/moby/buildkit/api/services/control"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// testStream reuses the receive buffer so that successive frames can overwrite it.
type testStream struct {
	grpc.ClientStream
	frames       []string
	recvErr      error
	closeSendErr error

	// If set, block the first receive until CloseSend runs.
	reading chan struct{}
	closing chan struct{}
}

func (s *testStream) RecvMsg(m any) error {
	if s.reading != nil {
		close(s.reading)
		<-s.closing
		s.reading = nil
	}
	if len(s.frames) == 0 {
		if s.recvErr != nil {
			return s.recvErr
		}
		return io.EOF
	}
	msg := m.(*controlapi.BytesMessage)
	msg.Data = append(msg.Data[:0], s.frames[0]...)
	s.frames = s.frames[1:]
	return nil
}

func (s *testStream) CloseSend() error {
	if s.closing != nil {
		close(s.closing)
	}
	return s.closeSendErr
}

func TestClose(t *testing.T) {
	t.Parallel()

	errRecv := errors.New("receive failed")
	errSend := errors.New("close send failed")
	for _, tc := range []struct {
		name    string
		stream  *testStream
		prefix  string
		want    string
		wantErr error
	}{
		{"single", &testStream{frames: []string{"abc"}}, "", "abc", nil},
		{"multiple", &testStream{frames: []string{"abc", "de", "f"}}, "", "abcdef", nil},
		{"partial", &testStream{frames: []string{"abcde", "123456", "xyz"}}, "ab", "cde123456xyz", nil},
		{"recvError", &testStream{frames: []string{"abc"}, recvErr: errRecv}, "", "abc", errRecv},
		{"closeSendError", &testStream{closeSendErr: errSend}, "", "", errSend},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, closed := streamToConn(tc.stream)
			if tc.prefix != "" {
				buf := make([]byte, len(tc.prefix))
				n, err := c.Read(buf)
				require.NoError(t, err)
				require.Equal(t, tc.prefix, string(buf[:n]))
			}

			err := c.Close()
			select {
			case <-closed:
			default:
				t.Fatal("Close did not close closeCh")
			}
			require.ErrorIs(t, err, tc.wantErr)
			require.NoError(t, c.Close())

			buf := make([]byte, len(tc.want))
			_, err = io.ReadFull(c, buf)
			require.NoError(t, err)
			require.Equal(t, tc.want, string(buf))
			n, err := c.Read(make([]byte, 1))
			require.Zero(t, n)
			if tc.stream.recvErr != nil {
				require.ErrorIs(t, err, tc.stream.recvErr)
			} else {
				require.ErrorIs(t, err, io.EOF)
			}
		})
	}
}

func TestConcurrentReadClose(t *testing.T) {
	t.Parallel()

	reading := make(chan struct{})
	c, _ := streamToConn(&testStream{
		frames:  []string{"abc", "12345"},
		reading: reading,
		closing: make(chan struct{}),
	})
	done := make(chan error, 1)
	go func() {
		<-reading
		done <- c.Close()
	}()

	buf := make([]byte, 1)
	n, err := c.Read(buf)
	require.NoError(t, <-done)
	require.NoError(t, err)
	require.Equal(t, "a", string(buf[:n]))
	data, err := io.ReadAll(c)
	require.NoError(t, err)
	require.Len(t, data, 7)
	require.Equal(t, "bc12345", string(data))
}
