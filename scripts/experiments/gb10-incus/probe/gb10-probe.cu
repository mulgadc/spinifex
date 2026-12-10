// gb10-probe: deterministic CUDA inference probe for the GB10 Incus spike.
// Runs a fixed two-layer MLP on the GPU and compares the result with
// constants. It never computes the model on the CPU, so there is no fallback.
#include <cuda_runtime.h>

#include <cstdio>
#include <cstdlib>
#include <cstring>

namespace {

constexpr int kBatch = 8;
constexpr int kIn = 64;
constexpr int kHidden = 32;
constexpr int kOut = 10;

// Every weight, input and activation is a small integer, so fp32 sums are
// exact and the result does not depend on summation order or GPU model.
constexpr long long kExpectedChecksum = -10674;
constexpr int kExpectedClasses[kBatch] = {8, 4, 5, 7, 3, 1, 1, 8};

enum ExitCode {
  kPass = 0,
  kUsage = 2,
  kNoGpu = 10,
  kCcMismatch = 11,
  kResultMismatch = 12,
  kCudaError = 13,
};

__global__ void mlp(const float* x, const float* w1, const float* b1,
                    const float* w2, const float* b2, float* out) {
  int b = blockIdx.x;
  __shared__ float hid[kHidden];
  for (int h = threadIdx.x; h < kHidden; h += blockDim.x) {
    float acc = b1[h];
    for (int n = 0; n < kIn; ++n) acc += w1[h * kIn + n] * x[b * kIn + n];
    hid[h] = acc > 0.0f ? acc : 0.0f;
  }
  __syncthreads();
  for (int o = threadIdx.x; o < kOut; o += blockDim.x) {
    float acc = b2[o];
    for (int h = 0; h < kHidden; ++h) acc += w2[o * kHidden + h] * hid[h];
    out[b * kOut + o] = acc;
  }
}

void json_str(const char* key, const char* val, bool comma = true) {
  std::printf("\"%s\":\"", key);
  for (const char* p = val; *p; ++p) {
    if (*p == '"' || *p == '\\') std::putchar('\\');
    if (static_cast<unsigned char>(*p) >= 0x20) std::putchar(*p);
  }
  std::printf("\"%s", comma ? "," : "");
}

int finish(int code, const char* status, cudaError_t err, const char* stage) {
  std::printf("{");
  json_str("probe", "gb10-probe/1");
  json_str("status", status);
  json_str("stage", stage);
  json_str("cuda_error", err == cudaSuccess ? "" : cudaGetErrorName(err));
  std::printf("\"exit_code\":%d}\n", code);
  return code;
}

// A missing device node, driver library or GPU all mean "no usable GPU" and
// must be distinguishable from a wrong answer or a crash.
bool is_no_gpu(cudaError_t err) {
  return err == cudaErrorNoDevice || err == cudaErrorInsufficientDriver ||
         err == cudaErrorDevicesUnavailable || err == cudaErrorNotPermitted ||
         err == cudaErrorSystemNotReady;
}

#define CHECK(call, stage)                                                \
  do {                                                                    \
    cudaError_t e_ = (call);                                              \
    if (e_ != cudaSuccess)                                                \
      return finish(is_no_gpu(e_) ? kNoGpu : kCudaError,                  \
                    is_no_gpu(e_) ? "no_gpu" : "cuda_error", e_, stage);  \
  } while (0)

}  // namespace

int main(int argc, char** argv) {
  int want_major = -1, want_minor = -1;
  for (int i = 1; i < argc; ++i) {
    if (std::strcmp(argv[i], "--expect-cc") == 0 && i + 1 < argc &&
        std::sscanf(argv[++i], "%d.%d", &want_major, &want_minor) == 2) {
      continue;
    }
    std::fprintf(stderr, "usage: %s [--expect-cc MAJOR.MINOR]\n", argv[0]);
    return kUsage;
  }

  int count = 0;
  CHECK(cudaGetDeviceCount(&count), "device_count");
  if (count < 1) return finish(kNoGpu, "no_gpu", cudaErrorNoDevice, "device_count");

  cudaDeviceProp prop;
  CHECK(cudaGetDeviceProperties(&prop, 0), "device_properties");
  int driver = 0, runtime = 0;
  CHECK(cudaDriverGetVersion(&driver), "driver_version");
  CHECK(cudaRuntimeGetVersion(&runtime), "runtime_version");
  char uuid[40];
  for (int i = 0; i < 16; ++i)
    std::snprintf(uuid + 2 * i, 3, "%02x",
                  static_cast<unsigned char>(prop.uuid.bytes[i]));

  if (want_major >= 0 && (prop.major != want_major || prop.minor != want_minor)) {
    std::printf("{");
    json_str("probe", "gb10-probe/1");
    json_str("status", "cc_mismatch");
    json_str("device", prop.name);
    std::printf("\"cc\":\"%d.%d\",\"expected_cc\":\"%d.%d\",\"exit_code\":%d}\n",
                prop.major, prop.minor, want_major, want_minor, kCcMismatch);
    return kCcMismatch;
  }

  float hx[kBatch * kIn], hw1[kHidden * kIn], hb1[kHidden];
  float hw2[kOut * kHidden], hb2[kOut], hout[kBatch * kOut];
  for (int b = 0; b < kBatch; ++b)
    for (int n = 0; n < kIn; ++n) hx[b * kIn + n] = (b * 13 + n * 17) % 7 - 3;
  for (int h = 0; h < kHidden; ++h) {
    hb1[h] = h % 5 - 2;
    for (int n = 0; n < kIn; ++n) hw1[h * kIn + n] = (h * 7 + n * 3) % 11 - 5;
  }
  for (int o = 0; o < kOut; ++o) {
    hb2[o] = o - 5;
    for (int h = 0; h < kHidden; ++h) hw2[o * kHidden + h] = (o * 5 + h * 11) % 9 - 4;
  }
  // A sentinel in the output buffer shows a kernel that did not run.
  for (float& v : hout) v = 1.0e9f;

  float *dx, *dw1, *db1, *dw2, *db2, *dout;
  CHECK(cudaMalloc(&dx, sizeof hx), "alloc");
  CHECK(cudaMalloc(&dw1, sizeof hw1), "alloc");
  CHECK(cudaMalloc(&db1, sizeof hb1), "alloc");
  CHECK(cudaMalloc(&dw2, sizeof hw2), "alloc");
  CHECK(cudaMalloc(&db2, sizeof hb2), "alloc");
  CHECK(cudaMalloc(&dout, sizeof hout), "alloc");
  CHECK(cudaMemcpy(dx, hx, sizeof hx, cudaMemcpyHostToDevice), "copy_in");
  CHECK(cudaMemcpy(dw1, hw1, sizeof hw1, cudaMemcpyHostToDevice), "copy_in");
  CHECK(cudaMemcpy(db1, hb1, sizeof hb1, cudaMemcpyHostToDevice), "copy_in");
  CHECK(cudaMemcpy(dw2, hw2, sizeof hw2, cudaMemcpyHostToDevice), "copy_in");
  CHECK(cudaMemcpy(db2, hb2, sizeof hb2, cudaMemcpyHostToDevice), "copy_in");
  CHECK(cudaMemcpy(dout, hout, sizeof hout, cudaMemcpyHostToDevice), "copy_in");

  mlp<<<kBatch, 32>>>(dx, dw1, db1, dw2, db2, dout);
  CHECK(cudaGetLastError(), "launch");
  CHECK(cudaDeviceSynchronize(), "kernel");
  CHECK(cudaMemcpy(hout, dout, sizeof hout, cudaMemcpyDeviceToHost), "copy_out");

  long long checksum = 0;
  int classes[kBatch];
  bool ok = true;
  for (int b = 0; b < kBatch; ++b) {
    int best = 0;
    for (int o = 0; o < kOut; ++o) {
      checksum += static_cast<long long>(hout[b * kOut + o]) * (b * kOut + o + 1);
      if (hout[b * kOut + o] > hout[b * kOut + best]) best = o;
    }
    classes[b] = best;
    ok = ok && best == kExpectedClasses[b];
  }
  ok = ok && checksum == kExpectedChecksum;

  int code = ok ? kPass : kResultMismatch;
  std::printf("{");
  json_str("probe", "gb10-probe/1");
  json_str("status", ok ? "pass" : "result_mismatch");
  json_str("device", prop.name);
  json_str("uuid", uuid);
  std::printf("\"cc\":\"%d.%d\",\"integrated\":%d,\"driver_version\":%d,"
              "\"runtime_version\":%d,\"checksum\":%lld,"
              "\"expected_checksum\":%lld,\"classes\":[",
              prop.major, prop.minor, prop.integrated, driver, runtime, checksum,
              kExpectedChecksum);
  for (int b = 0; b < kBatch; ++b) std::printf("%s%d", b ? "," : "", classes[b]);
  std::printf("],\"exit_code\":%d}\n", code);
  return code;
}
