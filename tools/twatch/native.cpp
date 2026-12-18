#include "Watch/WatchClient.h"
#include <iostream>
#include <string>

// One input line per tap or received frame. stdout is a machine-readable trace.
int main() {
  WatchClient client;
  SerialReply reply;
  std::string line;
  const std::string hex = "0123456789abcdef";
  while (std::getline(std::cin, line)) {
    bool send = false, ok = true;
    if (line.size() == 1 && line[0] >= '0' && line[0] <= '3')
      send = client.tap(line[0] - '0');
    else if (!line.empty()) {
      for (unsigned char ch : line)
        reply.feed(ch, client);
      ok = reply.feed('\n', client);
    }
    std::cout << (ok ? "ok" : "ignored") << '|';
    if (send)
      for (unsigned i = 0; i < client.length; i++)
        std::cout << hex[client.request[i] >> 4] << hex[client.request[i] & 15];
    for (auto key : client.keys)
      std::cout << '|' << key;
    std::cout << '|';
    for (auto c : std::string(client.text))
      std::cout << (c == '\n' ? '~' : c);
    std::cout << std::endl;
  }
}
