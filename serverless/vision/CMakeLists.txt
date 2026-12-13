cmake_minimum_required(VERSION 3.22)
project(numan_vision_worker VERSION 1.0.0 LANGUAGES CXX)

set(CMAKE_CXX_STANDARD 20)
set(CMAKE_CXX_STANDARD_REQUIRED ON)
set(CMAKE_CXX_EXTENSIONS OFF)

option(NUMAN_WITH_OPENCV "Enable OpenCV ORB & RANSAC homography" ON)
option(NUMAN_WITH_FAISS "Enable Faiss binary Hamming index backend" OFF)
option(NUMAN_WITH_META_PDQ "Enable Meta ThreatExchange reference PDQ headers" OFF)
option(NUMAN_BUILD_TESTS "Build C++ unit tests" ON)

find_package(Threads REQUIRED)
find_package(OpenSSL REQUIRED)
find_package(CURL REQUIRED)

if(NUMAN_WITH_OPENCV)
    find_package(OpenCV REQUIRED COMPONENTS core imgproc imgcodecs features2d calib3d)
endif()

if(NUMAN_WITH_FAISS)
    find_package(faiss REQUIRED)
endif()

add_library(numan_vision_core STATIC
    src/config.cpp
    src/hmac_auth.cpp
    src/binary_index.cpp
    src/orb_codec.cpp
)

target_include_directories(numan_vision_core PUBLIC ${CMAKE_CURRENT_SOURCE_DIR}/src)
target_link_libraries(numan_vision_core PUBLIC OpenSSL::Crypto Threads::Threads)

if(NUMAN_WITH_FAISS)
    target_compile_definitions(numan_vision_core PUBLIC NUMAN_WITH_FAISS=1)
    target_link_libraries(numan_vision_core PUBLIC faiss)
endif()

if(NUMAN_WITH_OPENCV)
    add_executable(vision-worker
        src/main.cpp
        src/s3_client.cpp
        src/pdq_extractor.cpp
        src/orb_extractor.cpp
        src/ransac_verifier.cpp
    )
    target_compile_definitions(vision-worker PRIVATE NUMAN_WITH_OPENCV=1)
    if(NUMAN_WITH_META_PDQ)
        target_compile_definitions(vision-worker PRIVATE NUMAN_WITH_META_PDQ=1)
    endif()
    target_link_libraries(vision-worker PRIVATE
        numan_vision_core
        ${OpenCV_LIBS}
        CURL::libcurl
        OpenSSL::SSL
        OpenSSL::Crypto
    )
    install(TARGETS vision-worker RUNTIME DESTINATION bin)
endif()

if(NUMAN_BUILD_TESTS)
    enable_testing()
    add_executable(vision_unit_tests tests/vision_unit_tests.cpp)
    target_link_libraries(vision_unit_tests PRIVATE numan_vision_core)
    add_test(NAME vision_unit_tests COMMAND vision_unit_tests)
endif()
