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

package main

import (
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
)

// controllerDefaults returns the settings every controller of the manager
// starts from. It keeps client-go's work queue: since v0.23 controller-runtime
// uses its own priority queue by default, which serves the objects of an
// informer's initial list and resync after changed ones and keeps one entry
// per object, so an event can absorb a requeue that was already scheduled.
// Changing to it is a scheduling change to be measured on its own.
func controllerDefaults() ctrlconfig.Controller {
	return ctrlconfig.Controller{UsePriorityQueue: new(false)}
}
