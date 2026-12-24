# Where the agent instance of a lab host lives (sourced, not run). Test tooling
# only, for a disposable test VM.
#
# host_names HOST sets, for the scripts that act on the host's agent:
#   AGENT_UNIT, SIGNER_UNIT   its units;
#   AG, SG, SOCKDIR           its state, signer key and signer socket directories.
# By default the instance has names of its own (several instances can share one
# test VM). BUNDLE=yes is a host installed from a host bundle
# (packaging/host-bundle/README): the packaged units and directories, one
# instance per machine, and no lab script installs a program, a unit or a
# manifest over the bundle's.
host_names() {
  if [ "${BUNDLE:-no}" = yes ]; then
    AGENT_UNIT=vrtg-agent
    SIGNER_UNIT=vrtg-agent-signer
    AG=/var/lib/virtrigaud-agent
    SG=/var/lib/virtrigaud-signer
    SOCKDIR=/run/virtrigaud-signer
  else
    AGENT_UNIT=vrtg-agent-$1
    SIGNER_UNIT=vrtg-agent-signer-$1
    AG=/var/lib/vrtg-agent-$1
    SG=/var/lib/vrtg-signer-$1
    SOCKDIR=/run/vrtg-signer-$1
  fi
}
