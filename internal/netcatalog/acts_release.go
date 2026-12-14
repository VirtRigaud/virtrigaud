//go:build !virtrigaud_dev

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


package netcatalog

// ActsOnCatalogue reports whether this build acts on network catalogue
// entries: false in a release build, which validates them but refuses every
// VM that uses one (NetworkAuthorized=False/DevelopmentBuildRequired) until
// anti-spoofing enforcement and address ownership are demonstrated.
const ActsOnCatalogue = false
