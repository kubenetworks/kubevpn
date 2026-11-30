package tunnel

import (
	"net"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

// packetReader converts framed datagrams into independently owned canonical
// packets. Deadline, diagnostics and role-specific policy remain with the caller.
type packetReader struct {
	conn net.Conn
}

type sizedDatagramReader interface {
	ReadDatagram(func(dataLength int) []byte) (int, error)
}

func (r *packetReader) read() (*packet, error) {
	if reader, ok := r.conn.(sizedDatagramReader); ok {
		var packet *packet
		n, err := reader.ReadDatagram(func(dataLength int) []byte {
			packet = newPacketFromPool(datagramHeaderLen + dataLength)
			return packet.data[datagramHeaderLen:]
		})
		if packet == nil {
			return nil, err
		}
		if err != nil {
			packet.release()
			return nil, err
		}
		packet.length = n
		return packet, nil
	}
	packet := newPacketFromPool(config.LargeBufferSize)
	n, err := r.conn.Read(packet.data[datagramHeaderLen:])
	if err != nil {
		packet.release()
		return nil, err
	}
	packet.length = n
	return packet, nil
}
