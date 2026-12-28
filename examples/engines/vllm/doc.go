// Package vllm holds an example vLLM engine: two engine packages (a
// container package with the vLLM image by digest, and a program package
// whose one file runs the vllm of an agent image built FROM that image), a
// kind: script profile that works with either, the agent image's
// Dockerfile, two fixed prompts, and tests: both packages import into a
// real engine store, the profile plans against a fake fleet (golden plans
// for both runtimes) and refuses what it must.
//
// Nothing here is used by Potluck itself. See README.md.
package vllm
