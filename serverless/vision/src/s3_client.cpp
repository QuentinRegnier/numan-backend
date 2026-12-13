#include "s3_client.hpp"
#include "hmac_auth.hpp"

#include <curl/curl.h>
#include <openssl/hmac.h>
#include <openssl/sha.h>

#include <ctime>
#include <iomanip>
#include <sstream>

namespace numan::vision {

namespace {

std::size_t write_vec_cb(void* ptr, std::size_t size, std::size_t nmemb, void* userdata) {
    const std::size_t total = size * nmemb;
    auto* out = static_cast<std::vector<std::uint8_t>*>(userdata);
    const auto* bytes = static_cast<const std::uint8_t*>(ptr);
    out->insert(out->end(), bytes, bytes + total);
    return total;
}

std::string hmac_raw(const std::string& key, const std::string& data) {
    unsigned char out[EVP_MAX_MD_SIZE];
    unsigned int len = 0;
    HMAC(EVP_sha256(),
         key.data(),
         static_cast<int>(key.size()),
         reinterpret_cast<const unsigned char*>(data.data()),
         data.size(),
         out,
         &len);
    return std::string(reinterpret_cast<const char*>(out), len);
}

std::string sign_s3_v4_auth(
    const WorkerConfig& cfg,
    const std::string& method,
    const std::string& canonical_uri,
    const std::string& payload_hash,
    const std::string& amz_date,
    const std::string& date_stamp) {
    const std::string canonical_headers =
        "host:" + cfg.minio_endpoint + "\n" +
        "x-amz-content-sha256:" + payload_hash + "\n" +
        "x-amz-date:" + amz_date + "\n";
    const std::string signed_headers = "host;x-amz-content-sha256;x-amz-date";
    const std::string canonical_request =
        method + "\n" + canonical_uri + "\n\n" + canonical_headers + "\n" + signed_headers + "\n" + payload_hash;

    const std::string credential_scope = date_stamp + "/" + cfg.minio_region + "/s3/aws4_request";
    const std::string string_to_sign =
        "AWS4-HMAC-SHA256\n" + amz_date + "\n" + credential_scope + "\n" + sha256_hex(canonical_request);

    const std::string k_date = hmac_raw("AWS4" + cfg.minio_secret_key, date_stamp);
    const std::string k_region = hmac_raw(k_date, cfg.minio_region);
    const std::string k_service = hmac_raw(k_region, "s3");
    const std::string k_signing = hmac_raw(k_service, "aws4_request");
    const std::string sig = hmac_sha256_hex(k_signing, string_to_sign);

    return "AWS4-HMAC-SHA256 Credential=" + cfg.minio_access_key + "/" + credential_scope +
           ", SignedHeaders=" + signed_headers + ", Signature=" + sig;
}

void utc_timestamps(std::string& amz_date, std::string& date_stamp) {
    const std::time_t now = std::time(nullptr);
    std::tm gmt{};
    gmtime_r(&now, &gmt);
    char buf1[32]{};
    char buf2[16]{};
    std::strftime(buf1, sizeof(buf1), "%Y%m%dT%H%M%SZ", &gmt);
    std::strftime(buf2, sizeof(buf2), "%Y%m%d", &gmt);
    amz_date = buf1;
    date_stamp = buf2;
}

} // namespace

S3Client::S3Client(const WorkerConfig& cfg) : cfg_(cfg) {}

bool S3Client::get_object(const std::string& object_key, std::vector<std::uint8_t>& out_bytes, std::string& err_out) const {
    if (cfg_.minio_endpoint.empty()) {
        err_out = "MINIO_ENDPOINT is not configured";
        return false;
    }
    CURL* curl = curl_easy_init();
    if (!curl) {
        err_out = "curl_easy_init failed";
        return false;
    }

    std::string clean_key = object_key;
    while (!clean_key.empty() && clean_key.front() == '/') clean_key.erase(clean_key.begin());
    const std::string uri = "/" + cfg_.minio_bucket + "/" + clean_key;
    const std::string scheme = cfg_.minio_use_ssl ? "https://" : "http://";
    const std::string url = scheme + cfg_.minio_endpoint + uri;

    const std::string empty_hash = sha256_hex("");
    std::string amz_date;
    std::string date_stamp;
    utc_timestamps(amz_date, date_stamp);
    const std::string auth = sign_s3_v4_auth(cfg_, "GET", uri, empty_hash, amz_date, date_stamp);

    struct curl_slist* headers = nullptr;
    headers = curl_slist_append(headers, ("x-amz-date: " + amz_date).c_str());
    headers = curl_slist_append(headers, ("x-amz-content-sha256: " + empty_hash).c_str());
    headers = curl_slist_append(headers, ("Authorization: " + auth).c_str());

    out_bytes.clear();
    curl_easy_setopt(curl, CURLOPT_URL, url.c_str());
    curl_easy_setopt(curl, CURLOPT_HTTPHEADER, headers);
    curl_easy_setopt(curl, CURLOPT_WRITEFUNCTION, write_vec_cb);
    curl_easy_setopt(curl, CURLOPT_WRITEDATA, &out_bytes);
    curl_easy_setopt(curl, CURLOPT_TIMEOUT, 15L);

    const CURLcode rc = curl_easy_perform(curl);
    long status = 0;
    curl_easy_getinfo(curl, CURLINFO_RESPONSE_CODE, &status);
    curl_slist_free_all(headers);
    curl_easy_cleanup(curl);

    if (rc != CURLE_OK) {
        err_out = std::string("curl GET failed: ") + curl_easy_strerror(rc);
        return false;
    }
    if (status < 200 || status >= 300) {
        err_out = "S3 GET returned HTTP " + std::to_string(status);
        return false;
    }
    return true;
}

bool S3Client::put_object(const std::string& object_key, const std::vector<std::uint8_t>& bytes, const std::string& content_type, std::string& err_out) const {
    if (cfg_.minio_endpoint.empty()) {
        err_out = "MINIO_ENDPOINT is not configured";
        return false;
    }
    CURL* curl = curl_easy_init();
    if (!curl) {
        err_out = "curl_easy_init failed";
        return false;
    }

    std::string clean_key = object_key;
    while (!clean_key.empty() && clean_key.front() == '/') clean_key.erase(clean_key.begin());
    const std::string uri = "/" + cfg_.minio_bucket + "/" + clean_key;
    const std::string scheme = cfg_.minio_use_ssl ? "https://" : "http://";
    const std::string url = scheme + cfg_.minio_endpoint + uri;

    const std::string body_str(reinterpret_cast<const char*>(bytes.data()), bytes.size());
    const std::string payload_hash = sha256_hex(body_str);
    std::string amz_date;
    std::string date_stamp;
    utc_timestamps(amz_date, date_stamp);
    const std::string auth = sign_s3_v4_auth(cfg_, "PUT", uri, payload_hash, amz_date, date_stamp);

    struct curl_slist* headers = nullptr;
    headers = curl_slist_append(headers, ("Content-Type: " + content_type).c_str());
    headers = curl_slist_append(headers, ("x-amz-date: " + amz_date).c_str());
    headers = curl_slist_append(headers, ("x-amz-content-sha256: " + payload_hash).c_str());
    headers = curl_slist_append(headers, ("Authorization: " + auth).c_str());

    std::vector<std::uint8_t> resp_sink;
    curl_easy_setopt(curl, CURLOPT_URL, url.c_str());
    curl_easy_setopt(curl, CURLOPT_CUSTOMREQUEST, "PUT");
    curl_easy_setopt(curl, CURLOPT_POSTFIELDS, bytes.data());
    curl_easy_setopt(curl, CURLOPT_POSTFIELDSIZE_LARGE, static_cast<curl_off_t>(bytes.size()));
    curl_easy_setopt(curl, CURLOPT_HTTPHEADER, headers);
    curl_easy_setopt(curl, CURLOPT_WRITEFUNCTION, write_vec_cb);
    curl_easy_setopt(curl, CURLOPT_WRITEDATA, &resp_sink);
    curl_easy_setopt(curl, CURLOPT_TIMEOUT, 15L);

    const CURLcode rc = curl_easy_perform(curl);
    long status = 0;
    curl_easy_getinfo(curl, CURLINFO_RESPONSE_CODE, &status);
    curl_slist_free_all(headers);
    curl_easy_cleanup(curl);

    if (rc != CURLE_OK) {
        err_out = std::string("curl PUT failed: ") + curl_easy_strerror(rc);
        return false;
    }
    if (status < 200 || status >= 300) {
        err_out = "S3 PUT returned HTTP " + std::to_string(status);
        return false;
    }
    return true;
}

} // namespace numan::vision
