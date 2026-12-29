# SPDX-License-Identifier: Apache-2.0
# cubeiaa: chunked DEFLATE compression for sparse memory images, with optional
# Intel IAA offload through the Intel Query Processing Library (QPL).
#
#   make                                             zlib only, runs anywhere
#   make WITH_QPL=1 QPL_DIR=/path/to/qpl/install     with the IAA engine
#   make test [WITH_QPL=1 QPL_DIR=...]

CC      ?= cc
CXX     ?= c++
AR      ?= ar
CFLAGS  ?= -O2 -g
CFLAGS  += -std=gnu11 -Wall -Wextra -Wno-unused-parameter -pthread -Iinclude
LDFLAGS ?=
WITH_QPL ?= 0
QPL_DIR  ?= /usr/local

SRCS    := src/cubeiaa.c src/eng_zlib.c
LD      := $(CC)
LIBS    := -lz
ifneq ($(WITH_QPL),0)
  SRCS   += src/eng_qpl.c
  CFLAGS += -DCUBEIAA_WITH_QPL=1 -I$(QPL_DIR)/include
  # libqpl.a is written in C++ and uses dlopen() to find the work queues.
  LD     := $(CXX)
  LIBS   += $(QPL_DIR)/lib64/libqpl.a -ldl
endif
OBJS    := $(SRCS:.c=.o)

all: cubeiaa cubeiaa-enginetest libcubeiaa.a

libcubeiaa.a: $(OBJS)
	$(AR) rcs $@ $^

cubeiaa: tools/cubeiaa.o tools/cubeiaa_serve.o tools/cubeiaa_snap.o libcubeiaa.a
	$(LD) $(LDFLAGS) -pthread -static-libgcc -o $@ $^ $(LIBS)

cubeiaa-enginetest: tools/enginetest.o libcubeiaa.a
	$(LD) $(LDFLAGS) -pthread -static-libgcc -o $@ $^ $(LIBS)

%.o: %.c include/cubeiaa.h src/eng_internal.h
	$(CC) $(CFLAGS) -c -o $@ $<

tools/cubeiaa_serve.o tools/cubeiaa.o: tools/cubeiaa_serve.h
tools/cubeiaa_snap.o tools/cubeiaa.o: tools/cubeiaa_snap.h

test: cubeiaa
	test/run_tests.sh ./cubeiaa

clean:
	rm -f cubeiaa cubeiaa-enginetest libcubeiaa.a $(OBJS) tools/cubeiaa.o tools/cubeiaa_serve.o tools/cubeiaa_snap.o \
	    tools/enginetest.o

.PHONY: all test clean
