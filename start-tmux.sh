#!/bin/bash

# Ensure the 'githubcard' session exists
if ! tmux has-session -t githubcard 2>/dev/null; then
  # Create a new session named 'githubcard', detached
  cd /workspaces/githubcard
  tmux new-session -d -s githubcard
fi
