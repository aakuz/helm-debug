package kube

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestPodLogReader(t *testing.T) {
	read := PodLogReader(kubefake.NewClientset())
	got, err := read(context.Background(), "prod", "web-1", "main", 5, true)
	if err != nil {
		t.Fatal(err)
	}
	if got != "fake logs" { // the client-go fake returns a fixed body
		t.Fatalf("log = %q", got)
	}
}

func TestPodLogReaderTail(t *testing.T) {
	tests := []struct {
		name string
		tail int64
		want *int64 // nil: no TailLines, the whole log
	}{
		{"positive tail", 5, new(int64(5))},
		{"zero reads the whole log", 0, nil},
		{"negative reads the whole log", -1, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			kc := kubefake.NewClientset()
			var opts *corev1.PodLogOptions
			kc.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
				if a.GetSubresource() != "log" {
					return false, nil, nil
				}
				opts, _ = a.(clienttesting.GenericAction).GetValue().(*corev1.PodLogOptions)
				return true, &runtime.Unknown{Raw: []byte("log")}, nil
			})
			if _, err := PodLogReader(kc)(context.Background(), "prod", "web-1", "main", tt.tail, false); err != nil {
				t.Fatal(err)
			}
			if opts == nil {
				t.Fatal("no log request recorded")
			}
			switch {
			case tt.want == nil && opts.TailLines != nil:
				t.Errorf("TailLines = %d, want unset", *opts.TailLines)
			case tt.want != nil && (opts.TailLines == nil || *opts.TailLines != *tt.want):
				t.Errorf("TailLines = %v, want %d", opts.TailLines, *tt.want)
			}
			if opts.LimitBytes == nil || *opts.LimitBytes != MaxLogBytes {
				t.Errorf("LimitBytes = %v, want %d (the cap stays)", opts.LimitBytes, MaxLogBytes)
			}
			if opts.Container != "main" {
				t.Errorf("Container = %q", opts.Container)
			}
		})
	}
}
