// Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
//     http://aws.amazon.com/apache2.0/
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package utils

import "time"

const (
	PollIntervalShort  = 2 * time.Second
	PollIntervalMedium = 10 * time.Second
	PollIntervalLong   = 20 * time.Second
	PollTimeout        = 30 * time.Second
	// ResourceCreationTimeout is the number of seconds till the controller waits
	// for the resource creation to complete
	ResourceCreationTimeout = 180 * time.Second
	// Windows Container Images are much larger in size and pulling them the first
	// time takes much longer, so have higher timeout for Windows Pod to be Ready
	WindowsPodsCreationTimeout = 240 * time.Second
	WindowsPodsDeletionTimeout = 60 * time.Second
	// PrivateIPReleaseTimeout is how long to wait for EC2 to free a terminated
	// instance's primary private IP so a new instance can take it over. EC2 holds
	// the IP anywhere from seconds to minutes, routinely over two minutes.
	PrivateIPReleaseTimeout = 5 * time.Minute
)
