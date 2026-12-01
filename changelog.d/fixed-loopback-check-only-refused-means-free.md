- The darwin OS-level sandbox's held-port check now reads only a refused
  connect (`ECONNREFUSED`) as "port free". Any other dial failure at loopback
  or a host address the grant reaches, such as `EMFILE`, `EACCES` or
  `ENETUNREACH`, refuses the run with `ErrOSLevelLoopbackCheckUnavailable`,
  naming the port, address and address class and wrapping the cause; before,
  such a failure passed as free. At a zone-suffixed IPv6 link-local or
  Tailscale tunnel address, any failure but a refusal skips the address for
  later ports like a timeout, and the logged warning names the cause.
  (epic 166 T1)
