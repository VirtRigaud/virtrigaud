/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package role

import pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"

// RuntimeFiles lists the files CHECK_RUNTIME reports, in the order of its
// answer. The helper answers each exactly once and the client refuses any
// other list.
func RuntimeFiles() []pb.RuntimeFile {
	return []pb.RuntimeFile{
		pb.RuntimeFile_RUNTIME_FILE_LAUNCHER,
		pb.RuntimeFile_RUNTIME_FILE_CLOUD_HYPERVISOR,
		pb.RuntimeFile_RUNTIME_FILE_CLOUD_HYPERVISOR_FIRMWARE,
		pb.RuntimeFile_RUNTIME_FILE_QEMU_IMG,
	}
}

// ValidRuntimeResult reports whether r is an answer CHECK_RUNTIME can give
// for its file: a digest exactly when the file is OK, a reason exactly when
// it is refused, and the reasons about the helper for the launcher only.
func ValidRuntimeResult(r *pb.RuntimeFileResult) bool {
	digest, reason := len(r.GetSha256()), r.GetReason()
	switch r.GetState() {
	case pb.RuntimeFileState_RUNTIME_FILE_STATE_ABSENT:
		return digest == 0 && reason == pb.RuntimeFileReason_RUNTIME_FILE_REASON_UNSPECIFIED
	case pb.RuntimeFileState_RUNTIME_FILE_STATE_REFUSED:
		if reason >= pb.RuntimeFileReason_RUNTIME_FILE_REASON_LAUNCHER_DIGEST && r.GetFile() != pb.RuntimeFile_RUNTIME_FILE_LAUNCHER {
			return false
		}
		return digest == 0 && reason != pb.RuntimeFileReason_RUNTIME_FILE_REASON_UNSPECIFIED
	case pb.RuntimeFileState_RUNTIME_FILE_STATE_OK:
		return digest == runtimeDigestLen && reason == pb.RuntimeFileReason_RUNTIME_FILE_REASON_UNSPECIFIED
	}
	return false
}

// runtimeDigestLen is the length of a SHA-256.
const runtimeDigestLen = 32
