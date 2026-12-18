/*
Copyright 2025 The Argoproj Authors.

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

package controllers

// The original file held source-structure checks that parsed internal/controller/pullrequest_controller.go
// (SCM call graph, RequeueAfter usage, finalizer helpers). They test implementation construction, not
// behaviour, and cannot apply to an implementation running as a separate process, so they were removed.
// See porting/wrcs-pr.md.
