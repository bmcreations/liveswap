// Host stand-in for the NDK's <android/log.h>, for hosttest/harness.c only.
#pragma once

enum { ANDROID_LOG_INFO = 4, ANDROID_LOG_ERROR = 6 };

int __android_log_print(int prio, const char *tag, const char *fmt, ...);
