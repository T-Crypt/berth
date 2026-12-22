// Copyright 2026 Trevin Tindall (T-Crypt)
// SPDX-License-Identifier: Apache-2.0

package redact

// words are the words Berth's own messages are made of: what the broker,
// the readers, the config check and the network errors under them say. Text
// keeps these and hides the rest, so a word missing here costs a report some
// detail and nothing else. Add one when a message loses its meaning. Names,
// paths and command lines never belong here.
const words = `
a about above absolute accounting acquire action actively adapter's adapters add address adopted
after again aged aging ago aground ahead alert alive all already always amd AMD amdgpu an and
another answer answered answers any anything anyway API APU are array as ask asked asking at
attached audio auto available awaiting away back backend background Bad base baseline baselines
batch be Bearer been before behind being berth Berth berthd Berth's beside board booking boolean
both boundary browser budget bump busy but by bytes call calls can cannot cap capacity capped
card Card cardN card's cards carries ceiling Celsius cgroup chains changed character checkpoint
checkpointed claim claimed claims class client Client.Timeout closed closes colliding collisions
come comes comfyui ComfyUI comma command complete compose compute compute-apps configured
confirmed connect connection consumer consumers contain container containers contested context
cordoned could count counter counters counting credential crit CUDA custom daemon days deadline
decided declared Decode default DEFAULT defined degrees denied destination device devices dial
did dies directly directory disagree discovery discrete docker does domain door down drain Drain
drained draining drains draw driver driver-confirmed DRM drm-client-id drop dropped dropping due
duplicate duration during empty ended ends engine engine's engines Engines entry enumerate
environment EOF Equal-priority Error estimates even every evicted evicting exceed exceeded
exceeds exclusive exclusive-process exec executable exit exited expected failed failing fallback
falling falls fan Fan-out far fdinfo fell field fields figure file fills find finish finishes
first fits fixed flipping float floor footprint footprints for forbidden Forbidden foreground
found Found fraction free freed frees free-space fresh from front full gateway Gateway gateway's
gave Get GET GiB give given gives goes gone got governed gpu GPU grace granted grants Grants
graphics group GTT gui h hand handing handoff handoffs has headers headroom health held HELP high
history hit hold holder holding holds hook host http https id ID identity idle if ignored image
immediately implemented in incompatible index inside inspect instead integer interactive Internal
interval invalid inventory i/o is it its itself Jan job jobs juggle keep keeping keeps kept
kernel's key keys killed killer killing kind Kokoro-FastAPI kv label landed lapsed last learned
lease leases Leases least ledger left lend lends lent lets like limit line Linux list listening
lists LM loaded lock locked longer loopback lost low LUID machine made manager map matches max
may measured memory metadata metrics MiB minimum missing mode model models Models Mon more most
moved ms must mutually name named names need needed needs needs-mib negative neither never new
newline next no No node nonempty non-negative normal not Not nothing number nvidia NVIDIA
nvidia-smi observation of off offload omit on once one only onto OOM op open OpenAI-compatible
opens operator or order other otherwise out outlived Output outside over overflow override own
owner page paired pairing park parked parking parse pass passed past path PATH PCI pdh peak Peak
peer peer's per per-message permission Phoenix pick picks pid pinned place platform podman policy
pools port positive POST power preempt prefetch Prefill pre-load pressure prio priority private
probe probing process Process processes Processes processing project Prompt protocol ps put query
queue queued RAM ranked ranking rate ratio reach reachable reached read readable reader reading
readings reads re-attach re-attached reclaim reconnect record recorded recording recovered
refused regular release released Released releasing reports request requests Requests required
requires re-read reset resident residual restart restarted restored resume resumed resuming retry
retrying return returned reused rule run running run's runs s same sample saved saving scan
schedule seconds seen selected sent separate server Server serves service Service session set
several shared shelf short show shows shut sigkill SIGKILL signal signalled signals sigterm
SIGTERM since size sized sizes skipped slice slot slots slow snapshot snapshots so Socket speak
speed squatted squatter squatters Squatters stale start started starting starts stat state status
stay stays still stop stopped stopping stops string stuck Studio submits subside successful such
sudo sum summed support supported survive survived switched systemd table tailnet take take-back
takes taking tcp tell temperature terminate text than that the them there this through ticket tie
tightened time timeout to today token tokens toml: took total training tries try ttl turn turns
twice two type TYPE types unattributed Unauthorized unavailable Unavailable uncordon under
unexpected unit unix unknown unleased unless-stopped unload unloaded unloading unmeasured
unpaired unpark unparked unprotected UNPROTECTED unreachable unreadable unsaved until up url URL
usage Usage use Use used user uses using usual utilization UUID value vanished variable version
VM VM's voice VRAM vs wait waited waiter waiting waits wake want warn WARNING was watched watts
way went what when where which while whole whose will window Windows with within without work
working would writes yet yield yielded zero`
