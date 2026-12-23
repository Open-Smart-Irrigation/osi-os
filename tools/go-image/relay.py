"""stdin/stdout to a TCP port on the host's loopback.

The emulator's closed network starts one of these per guest connection
(slirp guestfwd ...-cmd:), which is the guest's only way out.
"""
import os
import select
import socket
import sys


def main(port):
    with socket.create_connection(('127.0.0.1', port), timeout=10) as out:
        out.settimeout(None)
        ends = {0: out.fileno(), out.fileno(): 1}
        while ends:
            for fd in select.select(list(ends), [], [])[0]:
                data = os.read(fd, 65536)
                if not data:
                    if fd != 0:
                        return
                    out.shutdown(socket.SHUT_WR)
                    del ends[fd]
                    continue
                view = memoryview(data)
                while view:
                    view = view[os.write(ends[fd], view):]


if __name__ == '__main__':
    main(int(sys.argv[1]))
