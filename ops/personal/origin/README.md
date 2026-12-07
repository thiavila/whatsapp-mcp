# Private MCP origin ingress

An instance listens on loopback and forwards to one fixed MCP Unix socket.
A separate origin credential is required before the gateway reads or
forwards a request. OAuth tokens and incoming Host and Origin headers are
never forwarded. The upstream must be stateless and enforce its own
read-only mode and permitted-chat set.

Use port 18782 for WhatsApp or 18765 for Telegram. Configure a restricted OS
group for the socket and a different credential per origin. Keep the listener
off the public interface.
